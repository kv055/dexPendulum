package kraken

import (
	"commons/apierror"
	"context"
	"errors"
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
	rest       *derivatives.REST
	apiKey     string
	apiSecret  string
	nonce      *krakenapi.EpochCounter
	http       *http.Client
	instrument string
}

// WithInstrument configures the linear Kraken Futures perpetual contract used
// by CheckInstrument, CurrentPosition, and StreamPositions (defaults to PF_XBTUSD).
func (c *FuturesClient) WithInstrument(symbol string) *FuturesClient {
	if sym := strings.ToUpper(strings.TrimSpace(symbol)); sym != "" {
		c.instrument = sym
	}
	return c
}

func (c *FuturesClient) activeInstrument() string {
	if sym := strings.ToUpper(strings.TrimSpace(c.instrument)); sym != "" {
		return sym
	}
	return hedgeInstrument
}

func krakenSupportedLinearInstrument(symbol string) (string, string, bool) {
	switch strings.ToUpper(strings.TrimSpace(symbol)) {
	case "PF_XBTUSD":
		return "PF_XBTUSD", "USD", true
	case "PF_XBTEUR":
		return "PF_XBTEUR", "EUR", true
	default:
		return "", "", false
	}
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
	canonicalSymbol, _, supported := krakenSupportedLinearInstrument(symbol)
	if (side != "short" && side != "long") || !supported || !validLinearSize(btcNotional) {
		return nil, cex.NotSent(fmt.Errorf("kraken futures: require supported linear BTC perpetual (PF_XBTUSD/PF_XBTEUR) in whole 0.0001 BTC lots"))
	}
	symbol = canonicalSymbol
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
		Body: &derivatives.OrderRequest{OrderType: "mkt", Symbol: symbol, Side: krakenSide, Size: strconv.FormatFloat(btcNotional, 'f', 4, 64), ClientOrderID: strings.TrimSpace(clientOrderID), ReduceOnly: reduceOnly},
	})
	if err != nil {
		err = fmt.Errorf("kraken futures sendorder: %w", err)
		var reply *apierror.HTTPError
		if errors.As(err, &reply) && cex.RefusedStatus(reply.Status) {
			err = cex.Refused(err)
		}
		return nil, err
	}
	if resp.Result.Result != "success" {
		err := fmt.Errorf("kraken futures sendorder: result=%q error=%q", resp.Result.Result, resp.Result.Error)
		if futuresNotPlaced[resp.Result.Error] {
			err = cex.Refused(err)
		}
		return nil, err
	}
	// Kraken reports per-order rejections (e.g. insufficientAvailableFunds) inside
	// sendStatus while the top-level result stays "success". Only "placed" with a
	// real order id proves the hedge exists; anything else must fail here, never
	// pass a phantom fill downstream where it would be recorded as an open hedge.
	ss := resp.Result.SendStatus
	if !strings.EqualFold(strings.TrimSpace(ss.Status), "placed") {
		err := fmt.Errorf("kraken futures sendorder: rejected: status=%q error=%q order_id=%q", ss.Status, resp.Result.Error, ss.OrderID)
		if futuresNotPlaced[strings.TrimSpace(ss.Status)] {
			err = cex.Refused(err)
		}
		return nil, err
	}
	if strings.TrimSpace(ss.OrderID) == "" {
		return nil, fmt.Errorf("kraken futures sendorder: empty order_id (status=%q error=%q)", ss.Status, resp.Result.Error)
	}
	return &cex.FuturesOrderResult{Venue: "kraken_futures", Instrument: symbol, Side: side, OrderID: ss.OrderID, ClientOrderID: strings.TrimSpace(clientOrderID), Status: ss.Status}, nil
}

// futuresNotPlaced lists the replies that Kraken documents as "the order was not
// placed", and the errors that it returns before it looks at the order.
var futuresNotPlaced = map[string]bool{
	"invalidPrice": true, "invalidSize": true, "invalidSide": true, "invalidOrderType": true,
	"insufficientAvailableFunds": true, "selfFill": true, "tooManySmallOrders": true, "maxPositionViolation": true,
	"marketSuspended": true, "marketInactive": true, "outsidePriceCollar": true, "postWouldExecute": true,
	"iocWouldNotExecute": true, "wouldCauseLiquidation": true, "wouldNotReducePosition": true,
	"apiLimitExceeded": true, "authenticationError": true, "nonceBelowThreshold": true, "nonceDuplicate": true,
	"insufficientFunds": true, "marketUnavailable": true, "invalidArgument": true,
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
		Symbol        string   `json:"symbol"`
		OrderID       string   `json:"orderId"`
		OrderIDSnake  string   `json:"order_id"`
		ClientOrderID string   `json:"cliOrdId"`
		Side          string   `json:"side"`
		Quantity      float64  `json:"quantity"`
		Filled        *float64 `json:"filled"`
		FilledSize    *float64 `json:"filledSize"`
	}
	type orderEntry struct {
		Order  krakenOrder `json:"order"`
		Status string      `json:"status"`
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
		canonicalSymbol, _, supported := krakenSupportedLinearInstrument(symbol)
		if !supported || !strings.EqualFold(entry.Order.Symbol, canonicalSymbol) {
			return nil, fmt.Errorf("kraken futures: unexpected order instrument %q", entry.Order.Symbol)
		}
		symbol = canonicalSymbol
		// Both fields describe the same cumulative fill in native BTC units.
		var filledBTC float64
		switch filled, size := entry.Order.Filled, entry.Order.FilledSize; {
		case filled == nil && size == nil:
			// A missing amount is not an empty fill.
			return nil, fmt.Errorf("kraken futures: missing filled quantity")
		case filled != nil && size != nil && *filled != 0 && *size != 0 && *filled != *size:
			return nil, fmt.Errorf("kraken futures: conflicting cumulative fills")
		case filled != nil && *filled != 0 || size == nil:
			filledBTC = *filled
		default:
			filledBTC = *size
		}
		if filledBTC != 0 && !validLinearSize(filledBTC) {
			return nil, fmt.Errorf("kraken futures: invalid filled quantity")
		}
		krakenSide := strings.ToLower(strings.TrimSpace(entry.Order.Side))
		if krakenSide != "sell" && krakenSide != "buy" && krakenSide != "long" && krakenSide != "short" {
			return nil, fmt.Errorf("kraken futures: unknown order side")
		}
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
			Status:        normalizeKrakenOrderStatus(entry.Status, filledBTC, entry.Order.Quantity),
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
		return lower
	}
}

// PF_XBTUSD is a linear contract. Its order, fill and position quantities
// are all BTC, independent of price. Never silently round an invalid lot.
func validLinearSize(btc float64) bool {
	return cex.IsWholeSteps(btc, 0.0001)
}

// CheckInstrument is read-only and runs before the spot purchase.
func (c *FuturesClient) CheckInstrument(ctx context.Context, btc float64) error {
	inst, wantQuote, supported := krakenSupportedLinearInstrument(c.activeInstrument())
	if !supported {
		return fmt.Errorf("kraken futures: unsupported instrument %q", c.activeInstrument())
	}
	if !validLinearSize(btc) {
		return fmt.Errorf("kraken futures: %s requires whole 0.0001 BTC lots", inst)
	}
	type instrument struct {
		Symbol, Type, Base, Quote                 string
		ContractSize, MaxPositionSize             float64
		ContractValueTradePrecision               int
		Tradeable, Suspended, PostOnly, IsExpired bool
	}
	type result struct {
		Result      string
		Instruments []instrument
	}
	resp, err := callKraken[result](c, ctx, derivatives.RequestOptions{Method: "GET", Path: "/derivatives/api/v3/instruments"})
	if err != nil {
		return err
	}
	for _, v := range resp.Result.Instruments {
		if resp.Result.Result == "success" && v.Symbol == inst && v.Type == "flexible_futures" && v.Base == "BTC" && strings.EqualFold(v.Quote, wantQuote) && v.ContractSize == 1 && v.ContractValueTradePrecision == 4 && v.MaxPositionSize >= btc && v.Tradeable && !v.Suspended && !v.PostOnly && !v.IsExpired {
			return nil
		}
	}
	return fmt.Errorf("kraken futures: %s unavailable or contract specification changed", inst)
}

func (c *FuturesClient) restForContext(ctx context.Context) *derivatives.REST {
	clone := *c.rest
	clone.Executor = func(req *http.Request) (*http.Response, error) {
		return c.http.Do(req.WithContext(ctx))
	}
	clone.Nonce = c.nonce.Get
	return &clone
}

// MarkPrice returns the live mark price for symbol via the official Kraken
// Derivatives SDK (REST.Tickers).
func (c *FuturesClient) MarkPrice(ctx context.Context, symbol string) (float64, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		sym = c.activeInstrument()
	}
	resp, err := c.restForContext(ctx).Tickers()
	if err != nil {
		return 0, fmt.Errorf("kraken futures tickers (%s): %w", sym, err)
	}
	if resp == nil || !strings.EqualFold(strings.TrimSpace(resp.Result.Result), "success") {
		return 0, fmt.Errorf("kraken futures tickers: result=%q", resp.Result.Result)
	}
	for _, t := range resp.Result.Tickers {
		if !strings.EqualFold(strings.TrimSpace(t.Symbol), sym) {
			continue
		}
		var price float64
		if t.MarkPrice != nil {
			price = t.MarkPrice.Float64()
		}
		if !(price > 0) && t.Last != nil {
			price = t.Last.Float64()
		}
		if !(price > 0) || math.IsNaN(price) || math.IsInf(price, 0) {
			return 0, fmt.Errorf("kraken futures: invalid mark price %.8f for %s", price, sym)
		}
		return price, nil
	}
	return 0, fmt.Errorf("kraken futures: ticker %s not found", sym)
}

// AvailableMarginUSD returns the multi-collateral flexible-futures available
// margin (denominated in USD) via the official Kraken Derivatives SDK (REST.Accounts).
// PF_XBTUSD and PF_XBTEUR are flexible_futures contracts backed by the "flex" account.
func (c *FuturesClient) AvailableMarginUSD(ctx context.Context) (float64, error) {
	resp, err := c.restForContext(ctx).Accounts()
	if err != nil {
		return 0, fmt.Errorf("kraken futures accounts: %w", err)
	}
	if resp == nil || !strings.EqualFold(strings.TrimSpace(resp.Result.Result), "success") {
		return 0, fmt.Errorf("kraken futures accounts: result=%q", resp.Result.Result)
	}
	var flexMap map[string]any
	if rawFlex, ok := resp.Result.Accounts["flex"].(map[string]any); ok {
		flexMap = rawFlex
	} else {
		for _, acc := range resp.Result.Accounts {
			m, ok := acc.(map[string]any)
			if !ok {
				continue
			}
			if typ, _ := m["type"].(string); strings.EqualFold(strings.TrimSpace(typ), "multiCollateralMarginAccount") {
				flexMap = m
				break
			}
		}
	}
	if flexMap == nil {
		return 0, fmt.Errorf("kraken futures: flex multi-collateral margin account not found")
	}
	avail, ok := floatFromAny(flexMap["availableMargin"])
	if !ok || math.IsNaN(avail) || math.IsInf(avail, 0) || avail < 0 {
		return 0, fmt.Errorf("kraken futures: invalid availableMargin %v", flexMap["availableMargin"])
	}
	return avail, nil
}

// CurrentPosition uses the official SDK's authenticated request construction for
// the endpoint that is not modelled by v2.0.0 yet.
func (c *FuturesClient) CurrentPosition(ctx context.Context) (cex.HedgePositionUpdate, error) {
	inst, quote, supported := krakenSupportedLinearInstrument(c.activeInstrument())
	if !supported {
		return cex.HedgePositionUpdate{}, fmt.Errorf("kraken futures: unsupported instrument %q", c.activeInstrument())
	}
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
	if resp.Result.OpenPositions == nil {
		return cex.HedgePositionUpdate{}, fmt.Errorf("kraken futures: missing open positions")
	}
	update := cex.HedgePositionUpdate{Venue: "kraken_futures", Instrument: inst, Side: "flat", Currency: quote, UpdatedAt: time.Now().UTC().Format(time.RFC3339), Connected: true}
	matched := 0
	for _, pos := range resp.Result.OpenPositions {
		if !strings.EqualFold(pos.Symbol, inst) {
			continue
		}
		if math.IsNaN(pos.Size) || math.IsInf(pos.Size, 0) {
			return cex.HedgePositionUpdate{}, fmt.Errorf("kraken futures: invalid linear position size")
		}
		side := strings.ToLower(strings.TrimSpace(pos.Side))
		size := absFloat(pos.Size)
		if (side != "long" && side != "short") || !validLinearSize(size) {
			return cex.HedgePositionUpdate{}, fmt.Errorf("kraken futures: invalid linear position")
		}
		matched++
		if matched > 1 {
			return cex.HedgePositionUpdate{}, fmt.Errorf("kraken futures: multiple open position rows returned for %s", inst)
		}
		update.Side, update.EntryPrice, update.SizeBTC = side, pos.Price, size
	}
	return update, nil
}
