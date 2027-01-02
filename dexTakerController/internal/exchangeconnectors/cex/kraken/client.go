package kraken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	sharedkraken "commons/cexclient/kraken"
	"dexTakerController/internal/exchangeconnectors/cex"
	spot "github.com/krakenfx/api-go/v2/pkg/spot"
)

const (
	defaultBaseURL     = "https://api.kraken.com"
	pairFilterCacheTTL = 15 * time.Minute
)

// ErrSpotOrderNotFound is returned by QueryOrderByClientID when Kraken reports
// no matching open or closed order for the given client order id.
var ErrSpotOrderNotFound = errors.New("kraken spot order not found")

// PairFilter holds the trading status and precision/minimum rules for a Kraken
// spot pair from GET /0/public/AssetPairs.
type PairFilter struct {
	Pair         string
	Status       string
	LotDecimals  int
	PairDecimals int
	OrderMin     float64
	CostMin      float64
}

type cachedPairFilter struct {
	filter    PairFilter
	fetchedAt time.Time
}

// Client represents a client.
type Client struct {
	sdk    *sharedkraken.Client
	pairMu sync.Mutex
	pairs  map[string]cachedPairFilter
}

// DepositMethod represents a deposit method.
type DepositMethod struct {
	// Method is the method value for the deposit method.
	Method string `json:"method"`
	// Limit is the limit value for the deposit method.
	Limit bool `json:"limit"`
	// GenAddress is the wallet or peer address used by the deposit method.
	GenAddress bool `json:"gen-address"`
}

// DepositAddress represents a deposit address.
type DepositAddress struct {
	// Address is the wallet or peer address used by the deposit address.
	Address string `json:"address"`
	// ExpireTM is the expire tm value for the deposit address.
	ExpireTM string `json:"expiretm"`
	// New is the new value for the deposit address.
	New bool `json:"new,omitempty"`
}

// DepositAddressRequest represents a deposit address request.
type DepositAddressRequest struct {
	// Asset is the asset value for the deposit address request.
	Asset string
	// Method is the method value for the deposit address request.
	Method string
	// CreateNew is the create new value for the deposit address request.
	CreateNew bool
	// Amount is the amount value for the deposit address request.
	Amount string
}

// WithdrawRequest represents a withdraw request.
type WithdrawRequest struct {
	// Asset is the asset value for the withdraw request.
	Asset string
	// Key is the key value for the withdraw request.
	Key string
	// Address is the wallet or peer address used by the withdraw request.
	Address string
	// Method is the method value for the withdraw request.
	Method string
	// Amount is the amount value for the withdraw request.
	Amount string
}

// WithdrawMethod represents a withdraw method.
type WithdrawMethod struct {
	// Method is the method value for the withdraw method.
	Method string `json:"method"`
	// Limit is the limit value for the withdraw method.
	Limit bool `json:"limit"`
	// Fee is the fee reported for the withdraw method. Kraken returns this as either
	// a string or a nested object depending on asset/method, so keep it raw.
	Fee json.RawMessage `json:"fee"`
}

// WithdrawResponse represents a withdraw response.
type WithdrawResponse struct {
	// RefID is the ref id value for the withdraw response.
	RefID string `json:"refid"`
}

// WithdrawAddress is a saved (address book) withdrawal address.
type WithdrawAddress struct {
	// Address is the wallet or peer address used by the withdraw address.
	Address string `json:"address"`
	// Asset is the asset value for the withdraw address.
	Asset string `json:"asset"`
	// Method is the withdrawal method name for the withdraw address.
	Method string `json:"method"`
	// Key is the withdrawal key (label) configured on the account.
	Key string `json:"key"`
	// Tag is the optional tag/memo for the withdraw address.
	Tag string `json:"tag"`
	// Verified reports whether the address completed email confirmation.
	Verified bool `json:"verified"`
}

// DepositStatusRequest represents a deposit status request.
type DepositStatusRequest struct {
	// Asset is the asset value for the deposit status request.
	Asset string
	// Method is the method value for the deposit status request.
	Method string
	// StartTime records the relevant time for the deposit status request.
	StartTime *time.Time
	// EndTime records the relevant time for the deposit status request.
	EndTime *time.Time
}

// DepositStatusRecord represents a deposit status record.
type DepositStatusRecord struct {
	// Method is the method value for the deposit status record.
	Method string `json:"method"`
	// Asset is the asset value for the deposit status record.
	Asset string `json:"asset"`
	// RefID is the ref id value for the deposit status record.
	RefID string `json:"refid"`
	// TxID is the tx id value for the deposit status record.
	TxID string `json:"txid"`
	// Info is the info value for the deposit status record.
	Info string `json:"info"`
	// Amount is the amount value for the deposit status record.
	Amount string `json:"amount"`
	// Fee is the fee value reported for the deposit status record.
	Fee string `json:"fee"`
	// Time records the relevant time for the deposit status record.
	Time int64 `json:"time"`
	// Status is the current status of the deposit status record.
	Status string `json:"status"`
}

// WithdrawStatusRequest represents a withdraw status request.
type WithdrawStatusRequest struct {
	// Asset is the asset value for the withdraw status request.
	Asset string
	// Method is the method value for the withdraw status request.
	Method string
	// StartTime records the relevant time for the withdraw status request.
	StartTime *time.Time
	// EndTime records the relevant time for the withdraw status request.
	EndTime *time.Time
}

// WithdrawStatusRecord represents a withdraw status record.
type WithdrawStatusRecord struct {
	// Method is the method value for the withdraw status record.
	Method string `json:"method"`
	// Asset is the asset value for the withdraw status record.
	Asset string `json:"asset"`
	// RefID is the ref id value for the withdraw status record.
	RefID string `json:"refid"`
	// TxID is the tx id value for the withdraw status record.
	TxID string `json:"txid"`
	// Info is the info value for the withdraw status record.
	Info string `json:"info"`
	// Amount is the amount value for the withdraw status record.
	Amount string `json:"amount"`
	// Fee is the fee value reported for the withdraw status record.
	Fee string `json:"fee"`
	// Time records the relevant time for the withdraw status record.
	Time int64 `json:"time"`
	// Status is the current status of the withdraw status record.
	Status string `json:"status"`
}

// Balance identifies a balance.
type Balance map[string]string

type apiEnvelope[T any] struct {
	Error  []string `json:"error"`
	Result T        `json:"result"`
}

// NewClient creates a client.
func NewClient(baseURL, apiKey, secretKey string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return &Client{
		sdk: sharedkraken.New(apiKey, secretKey, sharedkraken.Options{BaseURL: baseURL}),
	}
}

// Name returns the exchange or bridge name.
func (c *Client) Name() string {
	return "kraken"
}

func isInvalidNonceErr(err, apiErr error) bool {
	if err != nil && strings.Contains(err.Error(), "EAPI:Invalid nonce") {
		return true
	}
	return apiErr != nil && strings.Contains(apiErr.Error(), "EAPI:Invalid nonce")
}

// Balance retrieves spot account balances via the official Kraken Spot SDK.
func (c *Client) Balance(ctx context.Context) (Balance, error) {
	resp, err := c.sdk.REST(ctx).Balances()
	var apiErr error
	if resp != nil {
		apiErr = resp.GetError()
	}
	if isInvalidNonceErr(err, apiErr) {
		c.sdk.BumpNonce()
		resp, err = c.sdk.REST(ctx).Balances()
	}
	if err != nil {
		return nil, fmt.Errorf("kraken: Balance: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return nil, fmt.Errorf("kraken: Balance: %w", apiErr)
	}
	out := make(Balance, len(resp.Result))
	for asset, amount := range resp.Result {
		if amount != nil {
			out[asset] = amount.String()
		}
	}
	return out, nil
}

// GetDepositMethods retrieves a deposit methods.
func (c *Client) GetDepositMethods(ctx context.Context, asset string) ([]DepositMethod, error) {
	form := url.Values{}
	form.Set("asset", asset)

	var resp apiEnvelope[[]DepositMethod]
	if err := c.privateRequest(ctx, "/0/private/DepositMethods", form, &resp); err != nil {
		return nil, err
	}
	return resp.Result, nil
}

// GetDepositAddresses retrieves a deposit addresses.
func (c *Client) GetDepositAddresses(ctx context.Context, asset, method string, createNew bool) ([]DepositAddress, error) {
	return c.GetDepositAddressesWithOptions(ctx, DepositAddressRequest{
		Asset:     asset,
		Method:    method,
		CreateNew: createNew,
	})
}

// GetDepositAddressesWithOptions retrieves a deposit addresses with options.
func (c *Client) GetDepositAddressesWithOptions(ctx context.Context, req DepositAddressRequest) ([]DepositAddress, error) {
	form := url.Values{}
	form.Set("asset", req.Asset)
	form.Set("method", req.Method)
	if req.CreateNew {
		form.Set("new", "true")
	}
	if req.Amount != "" {
		form.Set("amount", req.Amount)
	}

	var resp apiEnvelope[[]DepositAddress]
	if err := c.privateRequest(ctx, "/0/private/DepositAddresses", form, &resp); err != nil {
		return nil, err
	}
	return resp.Result, nil
}

// GetWithdrawMethods retrieves a withdraw methods.
func (c *Client) GetWithdrawMethods(ctx context.Context, asset string) ([]WithdrawMethod, error) {
	form := url.Values{}
	form.Set("asset", asset)

	var resp apiEnvelope[[]WithdrawMethod]
	if err := c.privateRequest(ctx, "/0/private/WithdrawMethods", form, &resp); err != nil {
		return nil, err
	}
	return resp.Result, nil
}

// GetWithdrawAddresses retrieves the saved (address book) withdrawal addresses
// via the official Kraken Spot SDK.
func (c *Client) GetWithdrawAddresses(ctx context.Context, asset string) ([]WithdrawAddress, error) {
	req := &spot.WithdrawAddressesRequest{Asset: asset}
	resp, err := c.sdk.REST(ctx).WithdrawAddresses(req)
	var apiErr error
	if resp != nil {
		apiErr = resp.GetError()
	}
	if isInvalidNonceErr(err, apiErr) {
		c.sdk.BumpNonce()
		resp, err = c.sdk.REST(ctx).WithdrawAddresses(req)
	}
	if err != nil {
		return nil, fmt.Errorf("kraken: WithdrawAddresses: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return nil, fmt.Errorf("kraken: WithdrawAddresses: %w", apiErr)
	}
	out := make([]WithdrawAddress, 0, len(resp.Result))
	for _, item := range resp.Result {
		out = append(out, WithdrawAddress{
			Address:  item.Address,
			Asset:    item.Asset,
			Method:   item.Method,
			Key:      item.Key,
			Tag:      item.Tag,
			Verified: item.Verified,
		})
	}
	return out, nil
}

// Withdraw withdraws funds using the configured bridge.
func (c *Client) Withdraw(ctx context.Context, req WithdrawRequest) (*WithdrawResponse, error) {
	form := url.Values{}
	form.Set("asset", req.Asset)
	form.Set("amount", req.Amount)
	if req.Key != "" {
		form.Set("key", req.Key)
	}
	if req.Address != "" {
		form.Set("address", req.Address)
	}
	if req.Method != "" {
		form.Set("method", req.Method)
	}

	var resp apiEnvelope[WithdrawResponse]
	if err := c.privateRequest(ctx, "/0/private/Withdraw", form, &resp); err != nil {
		return nil, err
	}
	return &resp.Result, nil
}

// GetDepositStatus retrieves recent deposit statuses via the official Kraken Spot SDK.
func (c *Client) GetDepositStatus(ctx context.Context, req DepositStatusRequest) ([]DepositStatusRecord, error) {
	sdkReq := &spot.DepositStatusRequest{
		Asset:  req.Asset,
		Method: req.Method,
	}
	if req.StartTime != nil {
		sdkReq.Start = strconv.FormatInt(req.StartTime.Unix(), 10)
	}
	if req.EndTime != nil {
		sdkReq.End = strconv.FormatInt(req.EndTime.Unix(), 10)
	}
	resp, err := c.sdk.REST(ctx).DepositStatus(sdkReq)
	var apiErr error
	if resp != nil {
		apiErr = resp.GetError()
	}
	if isInvalidNonceErr(err, apiErr) {
		c.sdk.BumpNonce()
		resp, err = c.sdk.REST(ctx).DepositStatus(sdkReq)
	}
	if err != nil {
		return nil, fmt.Errorf("kraken: DepositStatus: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return nil, fmt.Errorf("kraken: DepositStatus: %w", apiErr)
	}
	out := make([]DepositStatusRecord, 0, len(resp.Result))
	for _, item := range resp.Result {
		rec := DepositStatusRecord{
			Method: item.Method,
			Asset:  item.Asset,
			RefID:  item.RefID,
			TxID:   item.TxID,
			Info:   item.Info,
			Status: item.Status,
		}
		if item.Amount != nil {
			rec.Amount = item.Amount.String()
		}
		if item.Fee != nil {
			rec.Fee = item.Fee.String()
		}
		if !item.Time.IsZero() {
			rec.Time = item.Time.Unix()
		}
		out = append(out, rec)
	}
	return out, nil
}

// GetWithdrawStatus retrieves recent withdrawal statuses via the official Kraken Spot SDK.
func (c *Client) GetWithdrawStatus(ctx context.Context, req WithdrawStatusRequest) ([]WithdrawStatusRecord, error) {
	sdkReq := &spot.WithdrawStatusRequest{
		Asset:  req.Asset,
		Method: req.Method,
	}
	if req.StartTime != nil {
		sdkReq.Start = strconv.FormatInt(req.StartTime.Unix(), 10)
	}
	if req.EndTime != nil {
		sdkReq.End = strconv.FormatInt(req.EndTime.Unix(), 10)
	}
	resp, err := c.sdk.REST(ctx).WithdrawStatus(sdkReq)
	var apiErr error
	if resp != nil {
		apiErr = resp.GetError()
	}
	if isInvalidNonceErr(err, apiErr) {
		c.sdk.BumpNonce()
		resp, err = c.sdk.REST(ctx).WithdrawStatus(sdkReq)
	}
	if err != nil {
		return nil, fmt.Errorf("kraken: WithdrawStatus: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return nil, fmt.Errorf("kraken: WithdrawStatus: %w", apiErr)
	}
	out := make([]WithdrawStatusRecord, 0, len(resp.Result))
	for _, item := range resp.Result {
		out = append(out, WithdrawStatusRecord{
			Method: item.Method,
			Asset:  item.Asset,
			RefID:  item.Refid,
			TxID:   item.Txid,
			Info:   item.Info,
			Amount: item.Amount,
			Fee:    item.Fee,
			Time:   item.Time,
			Status: item.Status,
		})
	}
	return out, nil
}

// AddOrderResult is the result of a Kraken AddOrder call.
type AddOrderResult struct {
	// Descr describes the submitted order.
	Descr struct {
		// Order is the human-readable order description.
		Order string `json:"order"`
	} `json:"descr"`
	// TxID lists the transaction ids created for the order.
	TxID []string `json:"txid"`
}

// GetAssetPair fetches (and caches for 15 minutes) trading status, lot/price
// decimals, and minimum order size/cost for pair via the official Kraken SDK.
func (c *Client) GetAssetPair(ctx context.Context, pair string) (PairFilter, error) {
	key := strings.ToUpper(strings.TrimSpace(pair))
	if key == "" {
		return PairFilter{}, fmt.Errorf("kraken: pair is required")
	}
	c.pairMu.Lock()
	if cached, ok := c.pairs[key]; ok && time.Since(cached.fetchedAt) < pairFilterCacheTTL {
		c.pairMu.Unlock()
		return cached.filter, nil
	}
	c.pairMu.Unlock()

	resp, err := c.sdk.REST(ctx).AssetPairs(&spot.AssetPairsRequest{Pair: key})
	if err != nil {
		return PairFilter{}, fmt.Errorf("kraken: AssetPairs: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return PairFilter{}, fmt.Errorf("kraken: AssetPairs: %w", apiErr)
	}
	for name, entry := range resp.Result {
		f := PairFilter{
			Pair:         name,
			Status:       strings.TrimSpace(entry.Status),
			LotDecimals:  entry.LotDecimals,
			PairDecimals: entry.PairDecimals,
		}
		if entry.OrderMinimum != nil {
			if v := entry.OrderMinimum.Float64(); v > 0 {
				f.OrderMin = v
			}
		}
		if entry.CostMinimum != nil {
			if v := entry.CostMinimum.Float64(); v > 0 {
				f.CostMin = v
			}
		}
		c.pairMu.Lock()
		if c.pairs == nil {
			c.pairs = make(map[string]cachedPairFilter)
		}
		c.pairs[key] = cachedPairFilter{filter: f, fetchedAt: time.Now()}
		c.pairMu.Unlock()
		return f, nil
	}
	return PairFilter{}, fmt.Errorf("kraken: pair %s not found in AssetPairs", key)
}

// NormalizeOrderQty validates pair trading status and rounds qty UP to the
// pair's lot_decimals precision so downstream funding/refill is never short.
func NormalizeOrderQty(qty float64, f PairFilter) (float64, error) {
	if !(qty > 0) || math.IsNaN(qty) || math.IsInf(qty, 0) {
		return 0, fmt.Errorf("kraken: order quantity must be positive")
	}
	if f.Status != "" && !strings.EqualFold(strings.TrimSpace(f.Status), "online") {
		return 0, fmt.Errorf("kraken: pair %s is not online (status=%s)", f.Pair, f.Status)
	}
	decimals := f.LotDecimals
	if decimals <= 0 || decimals > 8 {
		decimals = 8
	}
	normalized := cex.RoundUpToStep(qty, math.Pow10(-decimals))
	if f.OrderMin > 0 && normalized < f.OrderMin {
		return 0, fmt.Errorf("%w: kraken: quantity %.8f BTC is below %s ordermin %.8f", cex.ErrBelowMinimum, normalized, f.Pair, f.OrderMin)
	}
	return normalized, nil
}

// NormalizeLimitPrice rounds maxPrice DOWN to the pair's pair_decimals so a
// limit IOC buy never breaches the caller's price ceiling.
func NormalizeLimitPrice(maxPrice float64, f PairFilter) (float64, error) {
	if !(maxPrice > 0) || math.IsNaN(maxPrice) || math.IsInf(maxPrice, 0) {
		return 0, fmt.Errorf("kraken: limit price must be positive")
	}
	decimals := f.PairDecimals
	if decimals < 0 || decimals > 8 {
		decimals = 1
	}
	price := cex.RoundDownToStep(maxPrice, math.Pow10(-decimals))
	if !(price > 0) {
		return 0, fmt.Errorf("kraken: normalized limit price must be positive")
	}
	return price, nil
}

// TickerAsk returns the current best ask price for pair via the official Kraken SDK.
func (c *Client) TickerAsk(ctx context.Context, pair string) (float64, error) {
	key := strings.ToUpper(strings.TrimSpace(pair))
	if key == "" {
		return 0, fmt.Errorf("kraken: pair is required")
	}
	resp, err := c.sdk.REST(ctx).Ticker(&spot.TickerRequest{Pair: key})
	if err != nil {
		return 0, fmt.Errorf("kraken: Ticker: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return 0, fmt.Errorf("kraken: Ticker: %w", apiErr)
	}
	for _, entry := range resp.Result {
		if len(entry.Ask) == 0 || entry.Ask[0] == nil {
			continue
		}
		ask := entry.Ask[0].Float64()
		if !(ask > 0) || math.IsNaN(ask) || math.IsInf(ask, 0) {
			return 0, fmt.Errorf("kraken: invalid ticker ask price %s for %s", entry.Ask[0].String(), key)
		}
		return ask, nil
	}
	return 0, fmt.Errorf("kraken: pair %s not found in Ticker", key)
}

// MarketBuy places a market buy order for volumeBTC of the base asset on pair (e.g. "XBTEUR").
func (c *Client) MarketBuy(ctx context.Context, pair string, volumeBTC float64) (*AddOrderResult, error) {
	return c.BuyWithOptions(ctx, pair, volumeBTC, 0, 1, "")
}

// BuyWithOptions places a buy order on pair via the official Kraken Spot SDK
// with quote-currency fees (fciq) and an optional client order id (cl_ord_id).
// When maxPrice > 0, it submits a LIMIT + IOC order capped at maxPrice so
// Kraken's matching engine enforces the maximum execution price.
func (c *Client) BuyWithOptions(ctx context.Context, pair string, volumeBTC, maxPrice float64, pairDecimals int, clientOrderID string) (*AddOrderResult, error) {
	req := &spot.AddOrderRequest{
		Pair:       pair,
		Type:       "buy",
		Volume:     strconv.FormatFloat(volumeBTC, 'f', -1, 64),
		OrderFlags: "fciq",
		ClOrdId:    strings.TrimSpace(clientOrderID),
	}
	if maxPrice > 0 {
		if pairDecimals < 0 || pairDecimals > 8 {
			pairDecimals = 1
		}
		req.OrderType = "limit"
		req.TimeInForce = "IOC"
		req.Price = strconv.FormatFloat(maxPrice, 'f', pairDecimals, 64)
	} else {
		req.OrderType = "market"
	}

	resp, err := c.sdk.REST(ctx).AddOrder(req)
	if resp != nil && resp.GetError() != nil {
		return nil, markRefusal(fmt.Errorf("kraken: AddOrder: %w", resp.GetError()), resp.Error)
	}
	if err != nil {
		return nil, fmt.Errorf("kraken: AddOrder: %w", err)
	}
	out := &AddOrderResult{TxID: resp.Result.ID}
	out.Descr.Order = resp.Result.Descr.Order
	return out, nil
}

// OrderInfo is a single order's status/fill details, as returned by QueryOrders.
type OrderInfo struct {
	// Status is the order status: "pending", "open", "closed", "canceled", "expired".
	Status string `json:"status"`
	// Vol is the requested order volume (base asset, BTC), as a decimal string.
	Vol string `json:"vol"`
	// VolExec is the executed volume (base asset, BTC), as a decimal string.
	VolExec string `json:"vol_exec"`
	// Cost is the total quote-currency cost of the fill, as a decimal string.
	Cost string `json:"cost"`
	// Fee is the total fee charged, as a decimal string (quote currency when fciq).
	Fee string `json:"fee"`
	// Price is the volume-weighted average fill price, as a decimal string.
	Price string `json:"price"`
	// ClOrdID is the optional client order id attached at submission.
	ClOrdID string `json:"cl_ord_id"`
	// OFlags is Kraken's comma-separated order flags (e.g. "fciq" or "fcib").
	OFlags string `json:"oflags"`
}

func orderInfoFromSDK(o *spot.Order) OrderInfo {
	if o == nil {
		return OrderInfo{}
	}
	decStr := func(d interface{ String() string }, nonNil bool) string {
		if !nonNil {
			return ""
		}
		return d.String()
	}
	return OrderInfo{
		Status:  o.Status,
		Vol:     decStr(o.Volume, o.Volume != nil),
		VolExec: decStr(o.VolumeExecuted, o.VolumeExecuted != nil),
		Cost:    decStr(o.Cost, o.Cost != nil),
		Fee:     decStr(o.Fee, o.Fee != nil),
		Price:   decStr(o.Price, o.Price != nil),
		ClOrdID: o.ClOrdID,
		OFlags:  o.OrderFlags,
	}
}

// QueryOrders retrieves order status/fill details for the given transaction id
// via the official Kraken Spot SDK.
func (c *Client) QueryOrders(ctx context.Context, txID string) (map[string]OrderInfo, error) {
	resp, err := c.sdk.REST(ctx).QueryOrders(&spot.QueryOrdersRequest{TxID: txID})
	if err != nil {
		return nil, fmt.Errorf("kraken: QueryOrders: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return nil, fmt.Errorf("kraken: QueryOrders: %w", apiErr)
	}
	out := make(map[string]OrderInfo, len(resp.Result))
	for id, closed := range resp.Result {
		out[id] = orderInfoFromSDK(closed.Order)
	}
	return out, nil
}

// QueryOrderByClientID looks up a spot order by cl_ord_id via the official
// Kraken Spot SDK's OpenOrders and ClosedOrders endpoints so timed-out Kraken
// buys can be reconciled without double-buying.
func (c *Client) QueryOrderByClientID(ctx context.Context, clientOrderID string) (string, OrderInfo, error) {
	want := strings.TrimSpace(clientOrderID)
	if want == "" {
		return "", OrderInfo{}, fmt.Errorf("kraken: client order id is required")
	}
	rest := c.sdk.REST(ctx)

	openResp, err := rest.OpenOrders(&spot.OpenOrdersRequest{ClOrdID: want})
	if err != nil {
		return "", OrderInfo{}, fmt.Errorf("kraken: OpenOrders: %w", err)
	}
	if apiErr := openResp.GetError(); apiErr != nil {
		return "", OrderInfo{}, fmt.Errorf("kraken: OpenOrders: %w", apiErr)
	}
	for txID, o := range openResp.Result.Open {
		oCopy := o
		if strings.EqualFold(strings.TrimSpace(oCopy.ClOrdID), want) {
			return txID, orderInfoFromSDK(&oCopy), nil
		}
	}

	closedResp, err := rest.ClosedOrders(&spot.ClosedOrdersRequest{ClOrdID: want})
	if err != nil {
		return "", OrderInfo{}, fmt.Errorf("kraken: ClosedOrders: %w", err)
	}
	if apiErr := closedResp.GetError(); apiErr != nil {
		return "", OrderInfo{}, fmt.Errorf("kraken: ClosedOrders: %w", apiErr)
	}
	for txID, closed := range closedResp.Result.Closed {
		if closed.Order != nil && strings.EqualFold(strings.TrimSpace(closed.Order.ClOrdID), want) {
			return txID, orderInfoFromSDK(closed.Order), nil
		}
	}
	return "", OrderInfo{}, fmt.Errorf("kraken: spot order %q: %w", want, ErrSpotOrderNotFound)
}

// ValidateOrderPermission probes whether the key may place orders by submitting
// a validated dry-run order via the official Kraken Spot SDK.
func (c *Client) ValidateOrderPermission(ctx context.Context, pair string) error {
	resp, err := c.sdk.REST(ctx).AddOrder(&spot.AddOrderRequest{
		Pair:      pair,
		Type:      "buy",
		OrderType: "market",
		Volume:    "0.0001",
		Validate:  true,
	})
	if err != nil {
		return fmt.Errorf("kraken: AddOrder: %w", err)
	}
	if apiErr := resp.GetError(); apiErr != nil {
		return fmt.Errorf("kraken: AddOrder: %w", apiErr)
	}
	return nil
}

func (c *Client) privateRequest(ctx context.Context, path string, form url.Values, out any) error {
	body := make(map[string]any, len(form))
	for key, values := range form {
		if len(values) != 0 {
			body[key] = values[len(values)-1]
		}
	}
	raw, err := c.sdk.PrivatePOST(ctx, path, path, body)
	if err != nil {
		return err
	}
	// Kraken often returns result as {} or null alongside errors; check the error
	// array before unmarshaling into a typed result so Invalid key / Permission denied
	// are not lost as decode failures.
	var probe struct {
		Error []string `json:"error"`
	}
	if err := json.Unmarshal(raw, &probe); err == nil && len(probe.Error) > 0 {
		return markRefusal(fmt.Errorf("kraken: %s: %s", path, strings.Join(probe.Error, ", ")), probe.Error)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("kraken: decode response: %w", err)
	}
	return krakenAPIError(path, out)
}

// markRefusal marks err when every error that Kraken returned means it did not
// carry out the order or withdrawal. A service error can still have done so.
func markRefusal[E any](err error, replies []E) error {
	for _, reply := range replies {
		if !refusedReply(fmt.Sprint(reply)) {
			return err
		}
	}
	return cex.Refused(err)
}

func refusedReply(reply string) bool {
	for _, prefix := range []string{"EAPI:", "EOrder:", "EFunding:", "EAccount:", "ETrade:", "EGeneral:Permission denied", "EGeneral:Invalid arguments"} {
		if strings.HasPrefix(reply, prefix) {
			return true
		}
	}
	return false
}

func krakenAPIError(path string, out any) error {
	switch envelope := out.(type) {
	case *apiEnvelope[[]DepositMethod]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[[]DepositAddress]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[[]WithdrawMethod]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[[]WithdrawAddress]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[WithdrawResponse]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[[]DepositStatusRecord]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[[]WithdrawStatusRecord]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[Balance]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[AddOrderResult]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	case *apiEnvelope[map[string]OrderInfo]:
		if len(envelope.Error) > 0 {
			return fmt.Errorf("kraken: %s: %s", path, strings.Join(envelope.Error, ", "))
		}
	}
	return nil
}
