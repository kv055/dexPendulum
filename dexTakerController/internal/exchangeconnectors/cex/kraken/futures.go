package kraken

import (
	"commons/apierror"
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"dexTakerController/internal/exchangeconnectors/cex"
	"github.com/krakenfx/api-go/v2/pkg/derivatives"
	krakenapi "github.com/krakenfx/api-go/v2/pkg/kraken"
)

const defaultFuturesBaseURL = "https://futures.kraken.com"

const (
	FuturesAccessNone     = "NO_ACCESS"
	FuturesAccessReadOnly = "READ_ONLY"
	FuturesAccessFull     = "FULL_ACCESS"
)

// FuturesClient adapts Kraken's official derivatives SDK. Its REST and WebSocket
// implementations own request signing and transport.
type FuturesClient struct {
	rest      *derivatives.REST
	apiKey    string
	apiSecret string
	nonce     *krakenapi.EpochCounter
	http      *http.Client
}

type FuturesAPIKeyInfo struct {
	APIKey      string                   `json:"apiKey"`
	AccountUID  string                   `json:"accountUid"`
	Permissions FuturesAPIKeyPermissions `json:"permissions"`
}

type FuturesAPIKeyPermissions struct {
	General  string `json:"general"`
	Transfer string `json:"transfer"`
}

func NewFuturesClient(apiKey, apiSecret string) *FuturesClient {
	return NewFuturesClientWithBaseURL("", apiKey, apiSecret)
}

func NewFuturesClientWithBaseURL(baseURL, apiKey, apiSecret string) *FuturesClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = os.Getenv("KRAKEN_FUTURES_API_BASE_URL")
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultFuturesBaseURL
	}
	rest := derivatives.NewREST()
	rest.BaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	rest.PublicKey = strings.TrimSpace(apiKey)
	rest.PrivateKey = strings.TrimSpace(apiSecret)
	httpClient := &http.Client{Timeout: 15 * time.Second}
	return &FuturesClient{rest: rest, apiKey: rest.PublicKey, apiSecret: rest.PrivateKey, nonce: krakenapi.NewEpochCounter(), http: httpClient}
}

type contextualREST struct {
	rest   *derivatives.REST
	ctx    context.Context
	client *http.Client
	nonce  func() string
}

func (r contextualREST) NewRequest(opts derivatives.RequestOptions) (*krakenapi.Request, error) {
	clone := *r.rest
	clone.Executor = func(req *http.Request) (*http.Response, error) {
		return r.client.Do(req.WithContext(r.ctx))
	}
	opts.Nonce = r.nonce
	return clone.NewRequest(opts)
}

func callKraken[T any](c *FuturesClient, ctx context.Context, opts derivatives.RequestOptions) (*derivatives.Response[T], error) {
	resp, err := derivatives.Call[T](contextualREST{rest: c.rest, ctx: ctx, client: c.http, nonce: c.nonce.Get}, opts)
	// Check the status before the decode error: a rejected order carries
	// Kraken's reason (e.g. insufficientAvailableFunds) or an HTML error page.
	if resp != nil && resp.Http != nil && resp.Http.Response != nil {
		if status := resp.Http.StatusCode; status < 200 || status >= 300 {
			return nil, fmt.Errorf("kraken futures: %w", apierror.FromBody(status, resp.Http.Body, "Kraken Futures"))
		}
	}
	if err != nil {
		return nil, err
	}
	if resp.Http == nil || resp.Http.Response == nil {
		return nil, fmt.Errorf("kraken futures: missing HTTP response")
	}
	return resp, nil
}

// CheckAPIKey uses the SDK's generic authenticated REST call because v2.0.0 has
// no dedicated wrapper for Futures' separate auth service endpoint.
func (c *FuturesClient) CheckAPIKey(ctx context.Context) (*FuturesAPIKeyInfo, error) {
	resp, err := callKraken[FuturesAPIKeyInfo](c, ctx, derivatives.RequestOptions{
		Method: "GET", Path: "/api/auth/v1/api-keys/v3/check", Auth: true,
	})
	if err != nil {
		return nil, fmt.Errorf("kraken futures check api key: %w", err)
	}
	info := resp.Result
	if strings.TrimSpace(info.Permissions.General) == "" && strings.TrimSpace(info.Permissions.Transfer) == "" {
		return nil, fmt.Errorf("kraken futures check api key: empty permissions in response")
	}
	return &info, nil
}

func (c *FuturesClient) PlaceOrder(ctx context.Context, symbol, side string, btcNotional float64, clientOrderID string) (*cex.FuturesOrderResult, error) {
	return c.placeOrder(ctx, symbol, side, btcNotional, clientOrderID, false)
}

// CloseOrder places a reduce-only market order that can only shrink the
// position, never grow or flip it. side is the close direction (the opposite
// of the open: a short is closed with "long"/buy).
func (c *FuturesClient) CloseOrder(ctx context.Context, symbol, side string, btcNotional float64, clientOrderID string) (*cex.FuturesOrderResult, error) {
	return c.placeOrder(ctx, symbol, side, btcNotional, clientOrderID, true)
}

func (c *FuturesClient) placeOrder(ctx context.Context, symbol, side string, btcNotional float64, clientOrderID string, reduceOnly bool) (*cex.FuturesOrderResult, error) {
	markPrice, err := c.fetchMarkPrice(ctx, symbol)
	if err != nil {
		return nil, fmt.Errorf("kraken futures mark price: %w", err)
	}
	contracts := int64(math.Round(btcNotional * markPrice))
	if contracts <= 0 {
		return nil, fmt.Errorf("kraken futures: computed contract size is zero (btcNotional=%.8f markPrice=%.2f)", btcNotional, markPrice)
	}
	krakenSide := "sell"
	if side == "long" {
		krakenSide = "buy"
	}
	type sendStatus struct {
		OrderID string `json:"order_id"`
		Status  string `json:"status"`
	}
	type sendResult struct {
		Result     string     `json:"result"`
		Error      string     `json:"error"`
		SendStatus sendStatus `json:"sendStatus"`
	}
	resp, err := callKraken[sendResult](c, ctx, derivatives.RequestOptions{
		Method: "POST", Path: "/derivatives/api/v3/sendorder", Auth: true,
		// The client order id is this trade's idempotency key: a timed-out
		// placement is reconciled by querying it back instead of blindly
		// re-placing.
		Body: &derivatives.OrderRequest{OrderType: "mkt", Symbol: symbol, Side: krakenSide, Size: strconv.FormatInt(contracts, 10), ClientOrderID: strings.TrimSpace(clientOrderID), ReduceOnly: reduceOnly},
	})
	if err != nil {
		return nil, fmt.Errorf("kraken futures sendorder: %w", err)
	}
	if resp.Result.Result != "success" {
		return nil, fmt.Errorf("kraken futures sendorder: result=%q error=%q", resp.Result.Result, resp.Result.Error)
	}
	// Kraken reports per-order rejections (e.g. insufficientAvailableFunds) inside
	// sendStatus while the top-level result stays "success". Only "placed" with a
	// real order id proves the hedge exists; anything else must fail here, never
	// pass a phantom fill downstream where it would be recorded as an open hedge.
	ss := resp.Result.SendStatus
	if !strings.EqualFold(strings.TrimSpace(ss.Status), "placed") {
		return nil, fmt.Errorf("kraken futures sendorder: rejected: status=%q error=%q order_id=%q", ss.Status, resp.Result.Error, ss.OrderID)
	}
	if strings.TrimSpace(ss.OrderID) == "" {
		return nil, fmt.Errorf("kraken futures sendorder: empty order_id (status=%q error=%q)", ss.Status, resp.Result.Error)
	}
	return &cex.FuturesOrderResult{Venue: "kraken_futures", Instrument: symbol, Side: side, OrderID: ss.OrderID, ClientOrderID: strings.TrimSpace(clientOrderID), Status: ss.Status}, nil
}

// QueryOrder returns the venue's record for one order, by exchange order id or by
// the client order id supplied at placement. At least one id is required; the
// exchange id wins when both are given.
//
// Kraken only reports orders that are still open or were filled/cancelled in the
// last few seconds, so an absence proves nothing: unlike the other venues this
// method never returns cex.ErrFuturesOrderNotFound. An unknown order yields an
// ambiguity error and the caller must park, never retry.
func (c *FuturesClient) QueryOrder(ctx context.Context, symbol, orderID, clientOrderID string) (*cex.FuturesOrderStatus, error) {
	orderID = strings.TrimSpace(orderID)
	clientOrderID = strings.TrimSpace(clientOrderID)
	if orderID == "" && clientOrderID == "" {
		return nil, fmt.Errorf("kraken futures query order: order id or client order id is required")
	}
	query := map[string]any{}
	lookup := clientOrderID
	if orderID != "" {
		query["orderIds"] = []string{orderID}
		lookup = orderID
	} else {
		query["cliOrdIds"] = []string{clientOrderID}
	}
	type krakenOrder struct {
		OrderID       string  `json:"orderId"`
		OrderIDSnake  string  `json:"order_id"`
		ClientOrderID string  `json:"cliOrdId"`
		Side          string  `json:"side"`
		Quantity      float64 `json:"quantity"`
		Filled        float64 `json:"filled"`
		FilledSize    float64 `json:"filledSize"`
	}
	type orderEntry struct {
		Order  krakenOrder `json:"order"`
		Status string     `json:"status"`
	}
	type statusResult struct {
		Result string       `json:"result"`
		Error  string       `json:"error"`
		Orders []orderEntry `json:"orders"`
	}
	resp, err := callKraken[statusResult](c, ctx, derivatives.RequestOptions{
		Method: "POST", Path: "/derivatives/api/v3/orders/status", Auth: true, Query: query,
	})
	if err != nil {
		return nil, fmt.Errorf("kraken futures orders/status: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(resp.Result.Result), "success") {
		return nil, fmt.Errorf("kraken futures orders/status: result=%q error=%q", resp.Result.Result, resp.Result.Error)
	}
	for _, entry := range resp.Result.Orders {
		id := entry.Order.OrderID
		if strings.TrimSpace(id) == "" {
			id = entry.Order.OrderIDSnake
		}
		if orderID != "" && !strings.EqualFold(strings.TrimSpace(id), orderID) {
			continue
		}
		if orderID == "" && !strings.EqualFold(strings.TrimSpace(entry.Order.ClientOrderID), clientOrderID) {
			continue
		}
		filledContracts := entry.Order.Filled + entry.Order.FilledSize
		var filledBTC float64
		if filledContracts > 0 {
			markPrice, merr := c.fetchMarkPrice(ctx, symbol)
			if merr != nil {
				return nil, fmt.Errorf("kraken futures query order %q: fill size unknown: %w", lookup, merr)
			}
			filledBTC = filledContracts / markPrice
		}
		krakenSide := strings.ToLower(strings.TrimSpace(entry.Order.Side))
		side := "short"
		if krakenSide == "buy" || krakenSide == "long" {
			side = "long"
		}
		return &cex.FuturesOrderStatus{
			Venue:         "kraken_futures",
			Instrument:    symbol,
			OrderID:       strings.TrimSpace(id),
			ClientOrderID: strings.TrimSpace(entry.Order.ClientOrderID),
			Side:          side,
			Status:        normalizeKrakenOrderStatus(entry.Status, filledContracts, entry.Order.Quantity),
			FilledBTC:     filledBTC,
		}, nil
	}
	return nil, fmt.Errorf("kraken futures query order %q: order not reported (Kraken only keeps open and seconds-old orders; outcome is ambiguous)", lookup)
}

// normalizeKrakenOrderStatus maps Kraken futures order states to the shared
// spelling, using the filled/quantity ratio to detect (partial) fills when the
// status text is unrecognized.
func normalizeKrakenOrderStatus(status string, filled, quantity float64) string {
	lower := strings.ToLower(strings.TrimSpace(status))
	switch {
	case strings.Contains(lower, "cancel"):
		return "cancelled"
	case strings.Contains(lower, "reject"):
		return "rejected"
	case strings.Contains(lower, "expir"):
		return "expired"
	case strings.Contains(lower, "partial"):
		return "partially_filled"
	case strings.Contains(lower, "fill") || strings.Contains(lower, "execut"):
		if quantity > 0 && filled+1e-9 < quantity {
			return "partially_filled"
		}
		return "filled"
	case strings.Contains(lower, "place") || strings.Contains(lower, "book") || strings.Contains(lower, "open") || strings.Contains(lower, "enter"):
		if filled > 0 {
			return "partially_filled"
		}
		return "open"
	default:
		if filled > 0 {
			if quantity > 0 && filled+1e-9 < quantity {
				return "partially_filled"
			}
			return "filled"
		}
		return lower
	}
}

func (c *FuturesClient) fetchMarkPrice(ctx context.Context, symbol string) (float64, error) {
	type ticker struct {
		Tag       string  `json:"tag"`
		MarkPrice float64 `json:"markPrice"`
	}
	type result struct {
		Tickers []ticker `json:"tickers"`
	}
	resp, err := callKraken[result](c, ctx, derivatives.RequestOptions{Method: "GET", Path: []any{"/derivatives/api/v3/tickers/", symbol}})
	if err != nil {
		return 0, err
	}
	if len(resp.Result.Tickers) == 0 || resp.Result.Tickers[0].MarkPrice <= 0 {
		return 0, fmt.Errorf("mark price is zero or negative")
	}
	return resp.Result.Tickers[0].MarkPrice, nil
}

// CurrentPosition uses the official SDK's authenticated request construction for
// the endpoint that is not modelled by v2.0.0 yet.
func (c *FuturesClient) CurrentPosition(ctx context.Context) (cex.HedgePositionUpdate, error) {
	type position struct {
		Side, Symbol string
		Price, Size  float64
	}
	type result struct {
		OpenPositions []position `json:"openPositions"`
		derivatives.DerivativesResponse
	}
	resp, err := callKraken[result](c, ctx, derivatives.RequestOptions{Method: "GET", Path: "/derivatives/api/v3/openpositions", Auth: true})
	if err != nil {
		return cex.HedgePositionUpdate{}, fmt.Errorf("kraken futures openpositions: %w", err)
	}
	if !strings.EqualFold(resp.Result.Result, "success") {
		return cex.HedgePositionUpdate{}, fmt.Errorf("kraken futures openpositions: result=%q", resp.Result.Result)
	}
	update := cex.HedgePositionUpdate{Venue: "kraken_futures", Instrument: hedgeInstrument, Side: "flat", Currency: "USD", UpdatedAt: time.Now().UTC().Format(time.RFC3339), Connected: true}
	for _, pos := range resp.Result.OpenPositions {
		if !strings.EqualFold(pos.Symbol, hedgeInstrument) {
			continue
		}
		update.Side, update.EntryPrice = strings.ToLower(pos.Side), pos.Price
		if pos.Price > 0 {
			update.SizeBTC = absFloat(pos.Size / pos.Price)
		}
		return update, nil
	}
	return update, nil
}
