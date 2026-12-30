package binance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	sdk "github.com/binance/binance-connector-go/common/v2/common"
	"math"
	"strconv"
	"strings"
	"time"

	sharedbinance "commons/cexclient/binance"
	"dexTakerController/internal/exchangeconnectors/cex"
	futures "github.com/binance/binance-connector-go/clients/derivativestradingusdsfutures"
	models "github.com/binance/binance-connector-go/clients/derivativestradingusdsfutures/src/restapi/models"
)

const defaultFuturesBaseURL = "https://fapi.binance.com"

// FuturesClient adapts Binance's official USDⓈ-M Futures SDK to the controller's
// hedge interface. The SDK handles authentication, signing and REST calls,
// including listen-key management.
type FuturesClient struct {
	client    *futures.BinanceDerivativesTradingUsdsFuturesClient
	apiKey    string
	secretKey string
	options   sharedbinance.Options
	symbol    string
}

// WithSymbol configures the default USDⓈ-M Futures perpetual symbol used by
// CurrentPosition, StreamPositions, and CheckInstrument when none is passed.
func (c *FuturesClient) WithSymbol(symbol string) *FuturesClient {
	if sym := strings.ToUpper(strings.TrimSpace(symbol)); sym != "" {
		c.symbol = sym
	}
	return c
}

func (c *FuturesClient) activeSymbol() string {
	if sym := strings.ToUpper(strings.TrimSpace(c.symbol)); sym != "" {
		return sym
	}
	return hedgeSymbol
}

func quoteAssetForSymbol(symbol string) string {
	if strings.HasSuffix(strings.ToUpper(strings.TrimSpace(symbol)), "USDC") {
		return "USDC"
	}
	return "USDT"
}

func NewFuturesClient(apiKey, apiSecret string) *FuturesClient {
	return NewFuturesClientWithBaseURL("", apiKey, apiSecret)
}

// NewFuturesClientWithBaseURL overrides only the REST endpoint. Stream users
// that need testnet or a mock server should use NewFuturesClientWithURLs.
func NewFuturesClientWithBaseURL(baseURL, apiKey, apiSecret string) *FuturesClient {
	return newFuturesClient(sharedbinance.Options{BaseURL: baseURL}, apiKey, apiSecret)
}

// NewFuturesClientWithURLs configures both REST and WebSocket endpoints. It is
// useful for testnet and deterministic stream tests.
func NewFuturesClientWithURLs(baseURL, websocketStreamsURL, apiKey, apiSecret string) *FuturesClient {
	return newFuturesClient(sharedbinance.Options{BaseURL: baseURL, WebsocketStreamsURL: websocketStreamsURL}, apiKey, apiSecret)
}

func newFuturesClient(options sharedbinance.Options, apiKey, apiSecret string) *FuturesClient {
	baseURL := options.BaseURL
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultFuturesBaseURL
	}
	options.BaseURL = strings.TrimRight(baseURL, "/")
	key := strings.TrimSpace(apiKey)
	secret := strings.TrimSpace(apiSecret)
	return &FuturesClient{
		client: sharedbinance.NewFutures(key, secret, options),
		apiKey: key, secretKey: secret, options: options,
	}
}

func (c *FuturesClient) PlaceOrder(ctx context.Context, symbol, side string, btcQty float64, leverage int, clientOrderID string) (*cex.FuturesOrderResult, error) {
	return c.placeOrder(ctx, symbol, side, btcQty, leverage, clientOrderID, false)
}

// CloseOrder places a reduce-only market order that can only shrink the
// position, never grow or flip it. side is the close direction (the opposite
// of the open: a short is closed with "long"/BUY). A reduce-only order larger
// than the position fills only up to the position size, so callers size the
// close from their own reconciled residual and treat a short fill as proof
// that less exposure remained.
func (c *FuturesClient) CloseOrder(ctx context.Context, symbol, side string, btcQty float64, clientOrderID string) (*cex.FuturesOrderResult, error) {
	return c.placeOrder(ctx, symbol, side, btcQty, 0, clientOrderID, true)
}

func (c *FuturesClient) placeOrder(ctx context.Context, symbol, side string, btcQty float64, leverage int, clientOrderID string, reduceOnly bool) (*cex.FuturesOrderResult, error) {
	if !reduceOnly && leverage > 0 {
		if err := c.setLeverage(ctx, symbol, leverage); err != nil && !isBinanceNoNeedToChange(err) {
			return nil, fmt.Errorf("binance futures set leverage (%s %dx): %w", symbol, leverage, err)
		}
	}

	binanceSide := models.NewAlgoOrderSideParameterSell
	if side == "long" {
		binanceSide = models.NewAlgoOrderSideParameterBuy
	}
	req := c.client.RestApi.TradeAPI.NewOrder(ctx).
		Symbol(symbol).
		Side(binanceSide).
		Type(models.PlaceMultipleOrdersBatchOrdersParameterInnerTypeMarket).
		Quantity(btcQty)
	if reduceOnly {
		req = req.ReduceOnly(models.NewAlgoOrderClosePositionParameterTrue)
	}
	// The client order id is this trade's idempotency key: a timed-out placement
	// is reconciled by querying it back instead of blindly re-placing.
	if id := strings.TrimSpace(clientOrderID); id != "" {
		req = req.NewClientOrderId(id)
	}
	resp, err := req.Execute()
	if err != nil {
		return nil, fmt.Errorf("binance futures order: %w", err)
	}
	return &cex.FuturesOrderResult{
		Venue: "binance_futures", Instrument: symbol, Side: side,
		OrderID:       strconv.FormatInt(resp.Data.GetOrderId(), 10),
		ClientOrderID: strings.TrimSpace(clientOrderID),
		Status:        strings.ToLower(resp.Data.GetStatus()),
	}, nil
}

// QueryOrder returns the venue's record for one order, by exchange order id or by
// the client order id supplied at placement. At least one id is required; the
// exchange id wins when both are given. A venue "order does not exist" reply
// maps to cex.ErrFuturesOrderNotFound. A single lookup is inconclusive.
// The close worker applies the time, retry and live exposure checks.
func (c *FuturesClient) QueryOrder(ctx context.Context, symbol, orderID, clientOrderID string) (*cex.FuturesOrderStatus, error) {
	orderID = strings.TrimSpace(orderID)
	clientOrderID = strings.TrimSpace(clientOrderID)
	if orderID == "" && clientOrderID == "" {
		return nil, fmt.Errorf("binance futures query order: order id or client order id is required")
	}
	req := c.client.RestApi.TradeAPI.QueryOrder(ctx).Symbol(symbol)
	if orderID != "" {
		numeric, err := strconv.ParseInt(orderID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("binance futures query order: invalid order id %q: %w", orderID, err)
		}
		req = req.OrderId(numeric)
	} else {
		req = req.OrigClientOrderId(clientOrderID)
	}
	resp, err := req.Execute()
	if err != nil {
		if isBinanceOrderNotFound(err) {
			return nil, fmt.Errorf("binance futures query order %q: %w", firstNonEmpty(orderID, clientOrderID), cex.ErrFuturesOrderNotFound)
		}
		return nil, fmt.Errorf("binance futures query order: %w", err)
	}
	// A mismatched response must never attribute another order to the
	// current trade or be interpreted as permission to place a new close.
	if resp.Data.GetOrderId() <= 0 ||
		(orderID != "" && strconv.FormatInt(resp.Data.GetOrderId(), 10) != orderID) ||
		(clientOrderID != "" && resp.Data.GetClientOrderId() != clientOrderID) ||
		!strings.EqualFold(resp.Data.GetSymbol(), symbol) ||
		(resp.Data.GetSide() != "BUY" && resp.Data.GetSide() != "SELL") {
		return nil, fmt.Errorf("binance futures query order: incomplete or mismatched order identity")
	}
	rawExec := strings.TrimSpace(resp.Data.GetExecutedQty())
	var executed float64
	if rawExec != "" {
		parsedExec, parseErr := strconv.ParseFloat(rawExec, 64)
		if parseErr != nil || math.IsNaN(parsedExec) || math.IsInf(parsedExec, 0) || parsedExec < 0 {
			return nil, fmt.Errorf("binance futures query order: invalid executedQty %q", rawExec)
		}
		executed = parsedExec
	}
	return &cex.FuturesOrderStatus{
		Venue:         "binance_futures",
		Instrument:    symbol,
		OrderID:       strconv.FormatInt(resp.Data.GetOrderId(), 10),
		ClientOrderID: resp.Data.GetClientOrderId(),
		Side:          normalizeFuturesSide(resp.Data.GetSide()),
		Status:        normalizeFuturesOrderStatus(resp.Data.GetStatus()),
		FilledBTC:     executed,
	}, nil
}

// isBinanceOrderNotFound matches the venue's "order does not exist" reply
// (code -2013). The caller must handle propagation delay and history expiry.
func isBinanceOrderNotFound(err error) bool {
	var bad *sdk.BadRequestError
	if !errors.As(err, &bad) {
		return false
	}
	// The pinned SDK returns the HTTP body after its status prefix.
	_, body, ok := strings.Cut(bad.Message, ", ")
	var reply struct {
		Code int `json:"code"`
	}
	return ok && json.Unmarshal([]byte(body), &reply) == nil && reply.Code == -2013
}

// normalizeFuturesSide maps BUY/SELL to long/short.
func normalizeFuturesSide(side string) string {
	if strings.EqualFold(strings.TrimSpace(side), "BUY") {
		return "long"
	}
	return "short"
}

// normalizeFuturesOrderStatus lowercases Binance order states and maps partial
// fills to the shared "partially_filled" spelling.
func normalizeFuturesOrderStatus(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PARTIALLY_FILLED":
		return "partially_filled"
	default:
		return strings.ToLower(strings.TrimSpace(status))
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// isBinanceNoNeedToChange matches Binance's idempotent -4046 error ("No need
// to change margin type." / "No need to change leverage.").
func isBinanceNoNeedToChange(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "-4046") || strings.Contains(msg, "no need to change")
}

// CheckPositionMode verifies the Binance Futures account is in One-Way Mode
// (dualSidePosition=false). Hedge Mode rejects orders without positionSide and
// causes silent mis-reads if left enabled.
func (c *FuturesClient) CheckPositionMode(ctx context.Context) error {
	resp, err := c.client.RestApi.AccountAPI.GetCurrentPositionMode(ctx).Execute()
	if err != nil {
		return fmt.Errorf("binance futures position mode check: %w", err)
	}
	if !resp.Data.HasDualSidePosition() {
		return fmt.Errorf("binance futures: missing position mode")
	}
	if resp.Data.GetDualSidePosition() {
		return fmt.Errorf("binance futures: Hedge Mode (dual-side position) is enabled; switch to One-Way Mode before automated hedging")
	}
	return nil
}

// CheckMultiAssetsMode verifies the Binance Futures account is in Single-Asset
// Mode (multiAssetsMargin=false). Multi-Assets Mode forbids ISOLATED margin
// (Binance error -4168) and would cause OpenHedge to fail after the spot fill.
func (c *FuturesClient) CheckMultiAssetsMode(ctx context.Context) error {
	resp, err := c.client.RestApi.AccountAPI.GetCurrentMultiAssetsMode(ctx).Execute()
	if err != nil {
		return fmt.Errorf("binance futures multi-assets mode check: %w", err)
	}
	if !resp.Data.HasMultiAssetsMargin() {
		return fmt.Errorf("binance futures: missing multi-assets mode")
	}
	if resp.Data.GetMultiAssetsMargin() {
		return fmt.Errorf("binance futures: Multi-Assets Mode is enabled (incompatible with ISOLATED margin); switch to Single-Asset Mode before automated hedging")
	}
	return nil
}

// EnsureIsolatedMargin switches symbol to ISOLATED margin mode so an adverse
// move on one perp hedge cannot liquidate unrelated futures collateral.
func (c *FuturesClient) EnsureIsolatedMargin(ctx context.Context, symbol string) error {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		sym = c.activeSymbol()
	}
	resp, err := c.client.RestApi.TradeAPI.ChangeMarginType(ctx).
		Symbol(sym).
		MarginType(models.ChangeMarginTypeMarginTypeParameterIsolated).
		Execute()
	if err == nil && resp.Data.GetCode() != 200 {
		return fmt.Errorf("binance futures: isolated margin not confirmed for %s", sym)
	}
	if err != nil && !isBinanceNoNeedToChange(err) {
		return fmt.Errorf("binance futures set isolated margin (%s): %w", sym, err)
	}
	return nil
}

// MarkPrice returns the current mark price for symbol from GET /fapi/v1/premiumIndex.
func (c *FuturesClient) MarkPrice(ctx context.Context, symbol string) (float64, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		sym = c.activeSymbol()
	}
	resp, err := c.client.RestApi.MarketDataAPI.MarkPrice(ctx).Symbol(sym).Execute()
	if err != nil {
		return 0, fmt.Errorf("binance futures mark price (%s): %w", sym, err)
	}
	var raw string
	if resp.Data.MarkPriceResponse1 != nil {
		raw = resp.Data.MarkPriceResponse1.GetMarkPrice()
	} else if resp.Data.MarkPriceResponse2 != nil {
		for _, item := range resp.Data.MarkPriceResponse2.Items {
			if strings.EqualFold(item.GetSymbol(), sym) {
				raw = item.GetMarkPrice()
				break
			}
		}
	}
	price, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || !(price > 0) {
		return 0, fmt.Errorf("binance futures: invalid mark price %q for %s", raw, sym)
	}
	return price, nil
}

// AvailableMargin returns the availableBalance for asset (e.g. "USDT" or "USDC")
// from GET /fapi/v3/balance.
func (c *FuturesClient) AvailableMargin(ctx context.Context, asset string) (float64, error) {
	want := strings.ToUpper(strings.TrimSpace(asset))
	if want == "" {
		want = quoteAssetForSymbol(c.activeSymbol())
	}
	resp, err := c.client.RestApi.AccountAPI.FuturesAccountBalanceV3(ctx).Execute()
	if err != nil {
		return 0, fmt.Errorf("binance futures balance (%s): %w", want, err)
	}
	for _, item := range resp.Data.Items {
		if !strings.EqualFold(strings.TrimSpace(item.GetAsset()), want) {
			continue
		}
		avail, err := strconv.ParseFloat(strings.TrimSpace(item.GetAvailableBalance()), 64)
		if err != nil {
			return 0, fmt.Errorf("binance futures parse %s available balance %q: %w", want, item.GetAvailableBalance(), err)
		}
		return avail, nil
	}
	return 0, nil
}

// CheckInstrument validates One-Way Mode, TRADING status, LOT_SIZE/MARKET_LOT_SIZE
// bounds and step precision, and MIN_NOTIONAL at the live mark price before spot
// capital is committed.
func (c *FuturesClient) CheckInstrument(ctx context.Context, symbol string, btcSize float64) error {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		sym = c.activeSymbol()
	}
	if !(btcSize > 0) || math.IsNaN(btcSize) || math.IsInf(btcSize, 0) {
		return fmt.Errorf("binance futures: hedge size must be positive")
	}
	if err := c.CheckPositionMode(ctx); err != nil {
		return err
	}
	if err := c.CheckMultiAssetsMode(ctx); err != nil {
		return err
	}
	return c.CheckSizeWithin(ctx, sym, btcSize, math.Inf(1))
}

// CheckSizeWithin intersects live market-lot and notional rules with the
// remaining BTC allowance for this quote. It never rounds a hedge up.
func (c *FuturesClient) CheckSizeWithin(ctx context.Context, sym string, btcSize, capBTC float64) error {
	lower, upper, stepSize, err := c.sizeBounds(ctx, sym, capBTC)
	if err != nil {
		return err
	}
	if !(lower > 0 && lower <= upper) {
		return fmt.Errorf("binance futures: no feasible %s hedge for this quote. Minimum %.8f BTC, available after reserves %.8f BTC, lot %.8f BTC", sym, lower, math.Max(0, capBTC), stepSize)
	}
	if !(btcSize+1e-12 >= lower) {
		return fmt.Errorf("binance futures: %s hedge %.8f BTC is below minimum %.8f BTC (maximum %.8f, lot %.8f)", sym, btcSize, lower, upper, stepSize)
	}
	if btcSize-1e-12 > upper {
		return fmt.Errorf("binance futures: %s hedge %.8f BTC exceeds maximum %.8f BTC (minimum %.8f, lot %.8f)", sym, btcSize, upper, lower, stepSize)
	}
	if steps := btcSize / stepSize; math.Abs(steps-math.Round(steps)) > 1e-6 {
		return fmt.Errorf("binance futures: %s requires whole %.8f BTC lots (got %.8f BTC)", sym, stepSize, btcSize)
	}
	return nil
}

// LargestSizeWithin returns the largest order the venue accepts without
// exceeding capBTC, or zero when capBTC is below the venue minimum.
func (c *FuturesClient) LargestSizeWithin(ctx context.Context, sym string, capBTC float64) (float64, error) {
	lower, upper, _, err := c.sizeBounds(ctx, sym, capBTC)
	if err != nil {
		return 0, err
	}
	if !(lower > 0 && lower <= upper) {
		return 0, nil
	}
	return math.Round(upper*1e8) / 1e8, nil
}

// sizeBounds reads the live lot and notional rules. upper is the largest whole
// lot at or below capBTC and can be smaller than lower.
func (c *FuturesClient) sizeBounds(ctx context.Context, sym string, capBTC float64) (lower, upper, stepSize float64, err error) {
	info, err := c.client.RestApi.MarketDataAPI.ExchangeInformation(ctx).Execute()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("binance futures exchange info (%s): %w", sym, err)
	}
	for _, entry := range info.Data.Symbols {
		if !strings.EqualFold(entry.GetSymbol(), sym) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(entry.GetStatus()), "TRADING") {
			return 0, 0, 0, fmt.Errorf("binance futures: %s is not TRADING (status=%s)", sym, entry.GetStatus())
		}
		var minQty, maxQty, minNotional float64
		for _, flt := range entry.Filters {
			switch strings.ToUpper(strings.TrimSpace(flt.GetFilterType())) {
			case "LOT_SIZE", "MARKET_LOT_SIZE":
				if v, err := strconv.ParseFloat(strings.TrimSpace(flt.GetMinQty()), 64); err == nil && v > minQty {
					minQty = v
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(flt.GetMaxQty()), 64); err == nil && v > 0 && (maxQty == 0 || v < maxQty) {
					maxQty = v
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(flt.GetStepSize()), 64); err == nil && v > stepSize {
					stepSize = v
				}
			case "MIN_NOTIONAL":
				if v, err := strconv.ParseFloat(strings.TrimSpace(flt.GetNotional()), 64); err == nil && v > minNotional {
					minNotional = v
				}
			}
		}
		if !(minQty > 0 && maxQty >= minQty && stepSize > 0) || math.IsInf(stepSize, 0) {
			return 0, 0, 0, fmt.Errorf("binance futures: incomplete %s lot rules", sym)
		}
		if minNotional > 0 {
			mark, err := c.MarkPrice(ctx, sym)
			if err != nil {
				return 0, 0, 0, err
			}
			if !(mark > 0) || math.IsInf(mark, 0) {
				return 0, 0, 0, fmt.Errorf("binance futures: invalid %s mark price", sym)
			}
			minQty = math.Max(minQty, minNotional/mark)
		}
		lower = math.Ceil((minQty-1e-12)/stepSize) * stepSize
		upper = math.Floor((math.Min(maxQty, capBTC)+1e-12)/stepSize) * stepSize
		return lower, upper, stepSize, nil
	}
	return 0, 0, 0, fmt.Errorf("binance futures: %s not found in exchangeInfo", sym)
}

func (c *FuturesClient) CurrentPosition(ctx context.Context) (cex.HedgePositionUpdate, error) {
	return c.currentPosition(ctx, false)
}

func (c *FuturesClient) currentPosition(ctx context.Context, beforeBuy bool) (cex.HedgePositionUpdate, error) {
	sym := c.activeSymbol()
	currency := quoteAssetForSymbol(sym)
	resp, err := c.client.RestApi.TradeAPI.PositionInformationV3(ctx).Symbol(sym).Execute()
	if err != nil {
		return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures position risk: %w", err)
	}
	update := cex.HedgePositionUpdate{Venue: "binance_futures", Instrument: sym, Side: "flat", Currency: currency, UpdatedAt: time.Now().UTC().Format(time.RFC3339), Connected: true}
	// V3 can return [] for a flat symbol. A missing array or data for a
	// different instrument cannot prove that a short has been closed.
	if resp.Data.Items == nil {
		return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures: missing position risk for %s", sym)
	}
	var netAmount float64
	nonZeroRows := 0
	hasLong := false
	hasShort := false
	for _, row := range resp.Data.Items {
		if !strings.EqualFold(row.GetSymbol(), sym) {
			return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures: unexpected position symbol for %s", sym)
		}
		if beforeBuy {
			margin, err := strconv.ParseFloat(row.GetOpenOrderInitialMargin(), 64)
			if err != nil || margin != 0 {
				return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures: open-order margin is nonzero or unavailable for %s", sym)
			}
		}
		rawAmt := strings.TrimSpace(row.GetPositionAmt())
		if rawAmt == "" {
			return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures position risk: empty positionAmt for %s", sym)
		}
		amount, parseErr := strconv.ParseFloat(rawAmt, 64)
		if parseErr != nil || math.IsNaN(amount) || math.IsInf(amount, 0) {
			return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures position risk: invalid positionAmt %q for %s", rawAmt, sym)
		}
		if amount == 0 {
			continue
		}
		if amount > 0 {
			hasLong = true
		} else {
			hasShort = true
		}
		nonZeroRows++
		netAmount += amount
		if nonZeroRows == 1 {
			update.MarkPrice = parseStringFloat(row.GetMarkPrice())
			update.Margin = parseStringFloat(row.GetIsolatedWallet())
			if rawEntry := strings.TrimSpace(row.GetEntryPrice()); rawEntry != "" {
				entry, entryErr := strconv.ParseFloat(rawEntry, 64)
				if entryErr != nil || math.IsNaN(entry) || math.IsInf(entry, 0) {
					return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures position risk: invalid entryPrice %q for %s", rawEntry, sym)
				}
				update.EntryPrice = entry
			}
		}
		if rawPnL := strings.TrimSpace(row.GetUnRealizedProfit()); rawPnL != "" {
			pnl, pnlErr := strconv.ParseFloat(rawPnL, 64)
			if pnlErr != nil || math.IsNaN(pnl) || math.IsInf(pnl, 0) {
				return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures position risk: invalid unRealizedProfit %q for %s", rawPnL, sym)
			}
			update.UnrealizedPnL += pnl
		}
	}
	if hasLong && hasShort {
		return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures position risk: opposing long and short positions detected for %s (Hedge Mode)", sym)
	}
	if nonZeroRows > 0 {
		update.SizeBTC = absFloat(netAmount)
		update.Side = sideFromSignedSize(netAmount)
	}
	return update, nil
}

// PrepareHedge runs only during execution. Check both regular and conditional
// orders, since a flat position can still have outstanding orders.
func (c *FuturesClient) PrepareHedge(ctx context.Context, btcSize float64, leverage int) error {
	sym := c.activeSymbol()
	if err := c.CheckPositionMode(ctx); err != nil {
		return err
	}
	if err := c.CheckMultiAssetsMode(ctx); err != nil {
		return err
	}
	pos, err := c.currentPosition(ctx, true)
	if err != nil {
		return err
	}
	if pos.Side != "flat" || pos.SizeBTC != 0 {
		return fmt.Errorf("binance futures: %s is no longer flat", sym)
	}
	orders, err := c.client.RestApi.TradeAPI.CurrentAllOpenOrders(ctx).Symbol(sym).Execute()
	if err != nil {
		return fmt.Errorf("binance futures check open orders: %w", err)
	}
	if orders.Data.Items == nil || len(orders.Data.Items) > 0 {
		return fmt.Errorf("binance futures: cannot confirm zero open orders for %s", sym)
	}
	algo, err := c.client.RestApi.TradeAPI.CurrentAllAlgoOpenOrders(ctx).Symbol(sym).Execute()
	if err != nil {
		return fmt.Errorf("binance futures check conditional orders: %w", err)
	}
	if algo.Data.Items == nil || len(algo.Data.Items) > 0 {
		return fmt.Errorf("binance futures: cannot confirm zero conditional orders for %s", sym)
	}
	mark, err := c.MarkPrice(ctx, sym)
	if err != nil {
		return err
	}
	if !(btcSize > 0) || leverage < 1 {
		return fmt.Errorf("binance futures: invalid hedge size or leverage")
	}
	if err := c.EnsureIsolatedMargin(ctx, sym); err != nil {
		return err
	}
	resp, err := c.client.RestApi.TradeAPI.ChangeInitialLeverage(ctx).Symbol(sym).Leverage(int64(leverage)).Execute()
	if err != nil {
		return fmt.Errorf("binance futures prepare leverage: %w", err)
	}
	limit, err := strconv.ParseFloat(resp.Data.GetMaxNotionalValue(), 64)
	if err != nil || !(limit >= btcSize*mark) || math.IsInf(limit, 0) || resp.Data.GetLeverage() != int64(leverage) || resp.Data.GetSymbol() != sym {
		return fmt.Errorf("binance futures: leverage or notional limit not confirmed for %s", sym)
	}
	return nil
}

func (c *FuturesClient) setLeverage(ctx context.Context, symbol string, leverage int) error {
	_, err := c.client.RestApi.TradeAPI.ChangeInitialLeverage(ctx).Symbol(symbol).Leverage(int64(leverage)).Execute()
	return err
}
