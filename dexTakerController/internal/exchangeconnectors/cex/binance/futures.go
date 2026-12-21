package binance

import (
	"context"
	"fmt"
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
// hedge interface. Authentication, signing, HTTP transport, and WebSocket
// transport remain owned by the SDK.
type FuturesClient struct {
	client    *futures.BinanceDerivativesTradingUsdsFuturesClient
	apiKey    string
	secretKey string
	options   sharedbinance.Options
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
	if leverage > 0 {
		if err := c.setLeverage(ctx, symbol, leverage); err != nil {
			// Leverage may already be set; reconciliation still makes a placement
			// attempt safe to continue.
			fmt.Printf("binance futures: set leverage warning: %v\n", err)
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
// maps to cex.ErrFuturesOrderNotFound (definitive proof the placement never
// landed); any other error is ambiguous and must park, never retry.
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
	executed, _ := strconv.ParseFloat(resp.Data.GetExecutedQty(), 64)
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
// (code -2013). Only this exact reply proves non-placement.
func isBinanceOrderNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "-2013") || strings.Contains(msg, "order does not exist")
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

func (c *FuturesClient) CurrentPosition(ctx context.Context) (cex.HedgePositionUpdate, error) {
	resp, err := c.client.RestApi.TradeAPI.PositionInformationV3(ctx).Symbol(hedgeSymbol).Execute()
	if err != nil {
		return cex.HedgePositionUpdate{}, fmt.Errorf("binance futures position risk: %w", err)
	}
	update := cex.HedgePositionUpdate{Venue: "binance_futures", Instrument: hedgeSymbol, Side: "flat", Currency: "USDT", UpdatedAt: time.Now().UTC().Format(time.RFC3339), Connected: true}
	for _, row := range resp.Data.Items {
		if !strings.EqualFold(row.GetSymbol(), hedgeSymbol) {
			continue
		}
		amount, _ := strconv.ParseFloat(row.GetPositionAmt(), 64)
		update.SizeBTC = absFloat(amount)
		update.Side = sideFromSignedSize(amount)
		update.EntryPrice, _ = strconv.ParseFloat(row.GetEntryPrice(), 64)
		update.UnrealizedPnL, _ = strconv.ParseFloat(row.GetUnRealizedProfit(), 64)
		return update, nil
	}
	return update, nil
}

func (c *FuturesClient) setLeverage(ctx context.Context, symbol string, leverage int) error {
	_, err := c.client.RestApi.TradeAPI.ChangeInitialLeverage(ctx).Symbol(symbol).Leverage(int64(leverage)).Execute()
	return err
}
