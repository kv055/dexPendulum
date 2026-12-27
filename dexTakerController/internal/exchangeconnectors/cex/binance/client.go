package binance

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	sharedbinance "commons/cexclient/binance"
	spot "github.com/binance/binance-connector-go/clients/spot"
	spotmodels "github.com/binance/binance-connector-go/clients/spot/src/restapi/models"
	wallet "github.com/binance/binance-connector-go/clients/wallet"
	walletmodels "github.com/binance/binance-connector-go/clients/wallet/src/restapi/models"
)

const (
	defaultBaseURL       = "https://api.binance.com"
	symbolFilterCacheTTL = 15 * time.Minute
)

// ErrSpotOrderNotFound is returned by QueryOrder when Binance explicitly
// confirms the order does not exist (code -2013).
var ErrSpotOrderNotFound = errors.New("binance spot order not found")

// SymbolFilter holds the trading status and quantity/price/notional rules for a
// Binance spot trading pair from GET /api/v3/exchangeInfo.
type SymbolFilter struct {
	Symbol      string
	Status      string
	MinQty      float64
	MaxQty      float64
	StepSize    float64
	TickSize    float64
	MinNotional float64
}

type cachedSymbolFilter struct {
	filter    SymbolFilter
	fetchedAt time.Time
}

// Client represents a client.
type Client struct {
	spot     *spot.BinanceSpotClient
	wallet   *wallet.BinanceWalletClient
	filterMu sync.Mutex
	filters  map[string]cachedSymbolFilter
}

// DepositAddressResponse represents a deposit address response.
type DepositAddressResponse struct {
	// Address is the wallet or peer address used by the deposit address response.
	Address string `json:"address"`
	// Coin names the asset or network for the deposit address response.
	Coin string `json:"coin"`
	// Tag is the tag value for the deposit address response.
	Tag string `json:"tag"`
	// URL is the endpoint URL.
	URL string `json:"url"`
	// IsDefault reports whether the deposit address response condition is true.
	IsDefault int `json:"isDefault"`
}

// WithdrawRequest represents a withdraw request.
type WithdrawRequest struct {
	// Coin names the asset or network for the withdraw request.
	Coin string
	// Address is the wallet or peer address used by the withdraw request.
	Address string
	// Amount is the amount value for the withdraw request.
	Amount string
	// Network names the asset or network for the withdraw request.
	Network string
	// AddressTag is the wallet or peer address used by the withdraw request.
	AddressTag string
	// WithdrawOrderID preserves additional source data for the withdraw request.
	WithdrawOrderID string
	// TransactionFeeFlag is the fee value reported for the withdraw request.
	TransactionFeeFlag *bool
	// Name is the name value for the withdraw request.
	Name string
	// WalletType is the wallet type value for the withdraw request.
	WalletType *int
	// RecvWindow is the recv window value for the withdraw request.
	RecvWindow int64
}

// WithdrawResponse represents a withdraw response.
type WithdrawResponse struct {
	// ID identifies the withdraw response.
	ID string `json:"id"`
}

// DepositHistoryParams represents a deposit history params.
type DepositHistoryParams struct {
	// Coin names the asset or network for the deposit history params.
	Coin string
	// Status is the current status of the deposit history params.
	Status *int
	// StartTime records the relevant time for the deposit history params.
	StartTime *time.Time
	// EndTime records the relevant time for the deposit history params.
	EndTime *time.Time
	// Offset is the offset value for the deposit history params.
	Offset *int
	// Limit is the limit value for the deposit history params.
	Limit *int
	// RecvWindow is the recv window value for the deposit history params.
	RecvWindow int64
}

// DepositRecord represents a deposit record.
type DepositRecord struct {
	// ID identifies the deposit record.
	ID string `json:"id"`
	// Amount is the amount value for the deposit record.
	Amount string `json:"amount"`
	// Coin names the asset or network for the deposit record.
	Coin string `json:"coin"`
	// Network names the asset or network for the deposit record.
	Network string `json:"network"`
	// Status is the current status of the deposit record.
	Status int `json:"status"`
	// Address is the wallet or peer address used by the deposit record.
	Address string `json:"address"`
	// AddressTag is the wallet or peer address used by the deposit record.
	AddressTag string `json:"addressTag"`
	// TxID is the tx id value for the deposit record.
	TxID string `json:"txId"`
	// InsertTime records the relevant time for the deposit record.
	InsertTime int64 `json:"insertTime"`
	// TransferType is the transfer type value for the deposit record.
	TransferType int `json:"transferType"`
	// ConfirmTimes records the relevant time for the deposit record.
	ConfirmTimes string `json:"confirmTimes"`
	// UnlockConfirm is the unlock confirm value for the deposit record.
	UnlockConfirm string `json:"unlockConfirm"`
}

// WithdrawHistoryParams represents a withdraw history params.
type WithdrawHistoryParams struct {
	// Coin names the asset or network for the withdraw history params.
	Coin string
	// WithdrawOrderID preserves additional source data for the withdraw history params.
	WithdrawOrderID string
	// Status is the current status of the withdraw history params.
	Status *int
	// StartTime records the relevant time for the withdraw history params.
	StartTime *time.Time
	// EndTime records the relevant time for the withdraw history params.
	EndTime *time.Time
	// Offset is the offset value for the withdraw history params.
	Offset *int
	// Limit is the limit value for the withdraw history params.
	Limit *int
	// RecvWindow is the recv window value for the withdraw history params.
	RecvWindow int64
}

// WithdrawRecord represents a withdraw record.
type WithdrawRecord struct {
	// ID identifies the withdraw record.
	ID string `json:"id"`
	// Amount is the amount value for the withdraw record.
	Amount string `json:"amount"`
	// TransactionFee is the fee value reported for the withdraw record.
	TransactionFee string `json:"transactionFee"`
	// Coin names the asset or network for the withdraw record.
	Coin string `json:"coin"`
	// Status is the current status of the withdraw record.
	Status int `json:"status"`
	// Address is the wallet or peer address used by the withdraw record.
	Address string `json:"address"`
	// ApplyTime records the relevant time for the withdraw record.
	ApplyTime string `json:"applyTime"`
	// Network names the asset or network for the withdraw record.
	Network string `json:"network"`
	// TransferType is the transfer type value for the withdraw record.
	TransferType int `json:"transferType"`
	// WithdrawOrderID preserves additional source data for the withdraw record.
	WithdrawOrderID string `json:"withdrawOrderId"`
	// TxID is the tx id value for the withdraw record.
	TxID string `json:"txId"`
}

// SpotBalance is a single asset balance from the spot account endpoint.
type SpotBalance struct {
	Asset  string `json:"asset"`
	Free   string `json:"free"`
	Locked string `json:"locked"`
}

// AccountInfo reports Binance account permissions and balances.
type AccountInfo struct {
	// UID is Binance's numeric account identifier when returned by /api/v3/account.
	UID int64 `json:"uid,omitempty"`
	// CanTrade is the can trade value for the account info.
	CanTrade bool `json:"canTrade"`
	// CanWithdraw preserves additional source data for the account info.
	CanWithdraw bool `json:"canWithdraw"`
	// CanDeposit is the can deposit value for the account info.
	CanDeposit bool `json:"canDeposit"`
}

// KeyRestrictions reports API-key-level permissions from Binance.
type KeyRestrictions struct {
	// IPRestrict reports whether the key is IP-restricted.
	IPRestrict bool `json:"ipRestrict"`
	// EnableReading reports whether the key can read account data.
	EnableReading bool `json:"enableReading"`
	// EnableSpotAndMarginTrading reports whether the key can trade spot/margin.
	EnableSpotAndMarginTrading bool `json:"enableSpotAndMarginTrading"`
	// EnableWithdrawals reports whether the key can withdraw funds.
	EnableWithdrawals bool `json:"enableWithdrawals"`
	// EnableFutures reports whether the key can trade USDⓈ-M/COIN-M futures (hedging).
	EnableFutures bool `json:"enableFutures"`
}

// WithdrawAddressEntry is a saved withdrawal address from the account address book.
type WithdrawAddressEntry struct {
	// Address is the wallet or peer address used by the withdraw address entry.
	Address string `json:"address"`
	// AddressTag is the optional tag/memo for the withdraw address entry.
	AddressTag string `json:"addressTag"`
	// Coin names the asset for the withdraw address entry.
	Coin string `json:"coin"`
	// Network names the blockchain network for the withdraw address entry.
	Network string `json:"network"`
	// Name is the user-defined label for the withdraw address entry.
	Name string `json:"name"`
	// WhiteStatus reports whether the address is whitelisted.
	WhiteStatus bool `json:"whiteStatus"`
}

// OrderFill is a single fill (partial execution) within a Binance order response.
type OrderFill struct {
	// Price is the fill price, as a decimal string.
	Price string `json:"price"`
	// Qty is the filled base-asset quantity for this fill, as a decimal string.
	Qty string `json:"qty"`
	// Commission is the fee charged for this fill, as a decimal string.
	Commission string `json:"commission"`
	// CommissionAsset is the asset the fee was charged in (may differ from the
	// quote currency, e.g. "BNB" when the fee-discount program is active).
	CommissionAsset string `json:"commissionAsset"`
	// TradeID is the exchange-assigned trade id for this fill.
	TradeID int64 `json:"tradeId"`
}

// OrderResponse is the result of a Binance spot order placement.
type OrderResponse struct {
	Side    string `json:"side"`
	OrigQty string `json:"origQty"`
	// Symbol is the trading symbol the order was placed on.
	Symbol string `json:"symbol"`
	// OrderID is the exchange-assigned order id.
	OrderID int64 `json:"orderId"`
	// ClientOrderID is the client-supplied idempotency key echoed by Binance.
	ClientOrderID string `json:"clientOrderId,omitempty"`
	// Status is the current order status (e.g. FILLED).
	Status string `json:"status"`
	// ExecutedQty is the filled base-asset quantity.
	ExecutedQty string `json:"executedQty"`
	// CummulativeQuoteQty is the filled quote-asset amount (spelling per Binance API).
	CummulativeQuoteQty string `json:"cummulativeQuoteQty"`
	// Fills lists the individual executions that made up this order. Present for
	// MARKET orders, which use Binance's default FULL response type.
	Fills []OrderFill `json:"fills"`
}

// NewClient creates a client.
func NewClient(baseURL, apiKey, secretKey string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	opts := sharedbinance.Options{BaseURL: strings.TrimRight(baseURL, "/")}
	return &Client{
		spot:    sharedbinance.NewSpot(apiKey, secretKey, opts),
		wallet:  sharedbinance.NewWallet(apiKey, secretKey, opts),
		filters: make(map[string]cachedSymbolFilter),
	}
}

// Name returns the exchange or bridge name.
func (c *Client) Name() string {
	return "binance"
}

// AccountInfo retrieves account capability and permission details.
func (c *Client) AccountInfo(ctx context.Context) (*AccountInfo, error) {
	resp, err := c.spot.RestApi.AccountAPI.GetAccount(ctx).Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("account info", false, err)
	}
	data := resp.Data
	var uid int64
	if rawUID, ok := data.GetUidOk(); ok && rawUID != nil && *rawUID > 0 {
		uid = *rawUID
	}
	return &AccountInfo{
		UID:         uid,
		CanTrade:    data.GetCanTrade(),
		CanWithdraw: data.GetCanWithdraw(),
		CanDeposit:  data.GetCanDeposit(),
	}, nil
}

// SpotBalances retrieves non-zero spot wallet balances.
func (c *Client) SpotBalances(ctx context.Context) ([]SpotBalance, error) {
	resp, err := c.spot.RestApi.AccountAPI.GetAccount(ctx).Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("spot balances", false, err)
	}
	balances := make([]SpotBalance, 0, len(resp.Data.Balances))
	for _, row := range resp.Data.Balances {
		balances = append(balances, SpotBalance{
			Asset:  row.GetAsset(),
			Free:   row.GetFree(),
			Locked: row.GetLocked(),
		})
	}
	return balances, nil
}

// KeyRestrictions retrieves API-key permission flags for the configured credentials.
func (c *Client) KeyRestrictions(ctx context.Context) (*KeyRestrictions, error) {
	resp, err := c.wallet.RestApi.AccountAPI.GetApiKeyPermission(ctx).Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("key restrictions", false, err)
	}
	data := resp.Data
	return &KeyRestrictions{
		IPRestrict:                 data.GetIpRestrict(),
		EnableReading:              data.GetEnableReading(),
		EnableSpotAndMarginTrading: data.GetEnableSpotAndMarginTrading(),
		EnableWithdrawals:          data.GetEnableWithdrawals(),
		EnableFutures:              data.GetEnableFutures(),
	}, nil
}

// WithdrawAddressList retrieves the saved (address book) withdrawal addresses.
func (c *Client) WithdrawAddressList(ctx context.Context) ([]WithdrawAddressEntry, error) {
	resp, err := c.wallet.RestApi.CapitalAPI.FetchWithdrawAddressList(ctx).Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("withdraw address list", false, err)
	}
	out := make([]WithdrawAddressEntry, 0, len(resp.Data.Items))
	for _, row := range resp.Data.Items {
		out = append(out, WithdrawAddressEntry{
			Address:     row.GetAddress(),
			AddressTag:  row.GetAddressTag(),
			Coin:        row.GetCoin(),
			Network:     row.GetNetwork(),
			Name:        row.GetName(),
			WhiteStatus: row.GetWhiteStatus(),
		})
	}
	return out, nil
}

// GetDepositAddress retrieves a deposit address.
func (c *Client) GetDepositAddress(ctx context.Context, coin, network string) (*DepositAddressResponse, error) {
	req := c.wallet.RestApi.CapitalAPI.DepositAddress(ctx).Coin(coin)
	if network != "" {
		req = req.Network(network)
	}
	resp, err := req.Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("deposit address", false, err)
	}
	return &DepositAddressResponse{
		Address: resp.Data.GetAddress(),
		Coin:    resp.Data.GetCoin(),
		Tag:     resp.Data.GetTag(),
		URL:     resp.Data.GetUrl(),
	}, nil
}

// ApplyWithdraw submits a withdrawal request to Binance.
func (c *Client) ApplyWithdraw(ctx context.Context, req WithdrawRequest) (*WithdrawResponse, error) {
	amount, err := strconv.ParseFloat(strings.TrimSpace(req.Amount), 64)
	if err != nil {
		return nil, fmt.Errorf("binance: withdraw amount: %w", err)
	}
	call := c.wallet.RestApi.CapitalAPI.Withdraw(ctx).
		Coin(req.Coin).
		Address(req.Address).
		Amount(amount)
	if req.Network != "" {
		call = call.Network(req.Network)
	}
	if req.AddressTag != "" {
		call = call.AddressTag(req.AddressTag)
	}
	if req.WithdrawOrderID != "" {
		call = call.WithdrawOrderId(req.WithdrawOrderID)
	}
	if req.TransactionFeeFlag != nil {
		call = call.TransactionFeeFlag(*req.TransactionFeeFlag)
	}
	if req.Name != "" {
		call = call.Name(req.Name)
	}
	if req.WalletType != nil {
		call = call.WalletType(int64(*req.WalletType))
	}
	if req.RecvWindow > 0 {
		call = call.RecvWindow(req.RecvWindow)
	}
	resp, err := call.Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("withdraw", true, err)
	}
	return &WithdrawResponse{ID: resp.Data.GetId()}, nil
}

// GetSymbolFilter fetches (and caches for 15 minutes) trading status, LOT_SIZE,
// MARKET_LOT_SIZE, and MIN_NOTIONAL/NOTIONAL filters for symbol.
func (c *Client) GetSymbolFilter(ctx context.Context, symbol string) (SymbolFilter, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		return SymbolFilter{}, fmt.Errorf("binance: symbol is required")
	}
	c.filterMu.Lock()
	if cached, ok := c.filters[sym]; ok && time.Since(cached.fetchedAt) < symbolFilterCacheTTL {
		c.filterMu.Unlock()
		return cached.filter, nil
	}
	c.filterMu.Unlock()

	resp, err := c.spot.RestApi.GeneralAPI.ExchangeInfo(ctx).Symbol(sym).Execute()
	if err != nil {
		return SymbolFilter{}, sharedbinance.WrapError("exchange info", false, err)
	}
	for _, entry := range resp.Data.Symbols {
		if !strings.EqualFold(entry.GetSymbol(), sym) {
			continue
		}
		f := SymbolFilter{
			Symbol: entry.GetSymbol(),
			Status: entry.GetStatus(),
		}
		for _, rawFilter := range entry.Filters {
			if rawFilter.LotSizeFilter != nil {
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.LotSizeFilter.GetMinQty()), 64); err == nil && v > f.MinQty {
					f.MinQty = v
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.LotSizeFilter.GetMaxQty()), 64); err == nil && v > 0 && (f.MaxQty == 0 || v < f.MaxQty) {
					f.MaxQty = v
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.LotSizeFilter.GetStepSize()), 64); err == nil && v > 0 {
					f.StepSize = v
				}
			}
			if rawFilter.MarketLotSizeFilter != nil {
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.MarketLotSizeFilter.GetMinQty()), 64); err == nil && v > f.MinQty {
					f.MinQty = v
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.MarketLotSizeFilter.GetMaxQty()), 64); err == nil && v > 0 && (f.MaxQty == 0 || v < f.MaxQty) {
					f.MaxQty = v
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.MarketLotSizeFilter.GetStepSize()), 64); err == nil && v > f.StepSize {
					f.StepSize = v
				}
			}
			if rawFilter.NotionalFilter != nil {
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.NotionalFilter.GetMinNotional()), 64); err == nil && v > f.MinNotional {
					f.MinNotional = v
				}
			}
			if rawFilter.MinNotionalFilter != nil {
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.MinNotionalFilter.GetMinNotional()), 64); err == nil && v > f.MinNotional {
					f.MinNotional = v
				}
			}
			if rawFilter.PriceFilter != nil {
				if v, err := strconv.ParseFloat(strings.TrimSpace(rawFilter.PriceFilter.GetTickSize()), 64); err == nil && v > 0 {
					f.TickSize = v
				}
			}
		}
		c.filterMu.Lock()
		if c.filters == nil {
			c.filters = make(map[string]cachedSymbolFilter)
		}
		c.filters[sym] = cachedSymbolFilter{filter: f, fetchedAt: time.Now()}
		c.filterMu.Unlock()
		return f, nil
	}
	return SymbolFilter{}, fmt.Errorf("binance: symbol %s not found in exchangeInfo", sym)
}

// NormalizeOrderQty validates symbol trading status and rounds qty UP to the
// symbol's LOT_SIZE stepSize so a downstream escrow/refill is never underfunded.
func NormalizeOrderQty(qty float64, f SymbolFilter) (float64, error) {
	if !(qty > 0) || math.IsNaN(qty) || math.IsInf(qty, 0) {
		return 0, fmt.Errorf("binance: order quantity must be positive")
	}
	if f.Status != "" && !strings.EqualFold(strings.TrimSpace(f.Status), "TRADING") {
		return 0, fmt.Errorf("binance: symbol %s is not TRADING (status=%s)", f.Symbol, f.Status)
	}
	normalized := qty
	if f.StepSize > 0 {
		steps := math.Ceil((qty - 1e-12) / f.StepSize)
		if steps < 1 {
			steps = 1
		}
		normalized = math.Round(steps*f.StepSize*1e8) / 1e8
	}
	if f.MinQty > 0 && normalized+1e-12 < f.MinQty {
		return 0, fmt.Errorf("binance: quantity %.8f BTC is below %s minQty %.8f", normalized, f.Symbol, f.MinQty)
	}
	if f.MaxQty > 0 && normalized-1e-12 > f.MaxQty {
		return 0, fmt.Errorf("binance: quantity %.8f BTC exceeds %s maxQty %.8f", normalized, f.Symbol, f.MaxQty)
	}
	return normalized, nil
}

// BookTickerAsk returns the current best ask price for symbol from GET /api/v3/ticker/bookTicker.
func (c *Client) BookTickerAsk(ctx context.Context, symbol string) (float64, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	resp, err := c.spot.RestApi.MarketAPI.TickerBookTicker(ctx).Symbol(sym).Execute()
	if err != nil {
		return 0, sharedbinance.WrapError("book ticker", false, err)
	}
	var askRaw string
	if resp.Data.TickerBookTickerResponse1 != nil {
		askRaw = resp.Data.TickerBookTickerResponse1.GetAskPrice()
	} else if resp.Data.TickerBookTickerResponse2 != nil {
		for _, item := range resp.Data.TickerBookTickerResponse2.Items {
			if strings.EqualFold(item.GetSymbol(), sym) {
				askRaw = item.GetAskPrice()
				break
			}
		}
	}
	ask, err := strconv.ParseFloat(strings.TrimSpace(askRaw), 64)
	if err != nil || !(ask > 0) {
		return 0, fmt.Errorf("binance: invalid book ticker ask price %q for %s", askRaw, sym)
	}
	return ask, nil
}

// MarketBuy places a market buy order for quantityBTC of the base asset on symbol (e.g. "BTCEUR").
func (c *Client) MarketBuy(ctx context.Context, symbol string, quantityBTC float64) (*OrderResponse, error) {
	return c.MarketBuyWithClientID(ctx, symbol, quantityBTC, "")
}

// MarketBuyWithClientID places a market buy order carrying an optional
// client-supplied idempotency key so timed-out requests can be reconciled by id.
func (c *Client) MarketBuyWithClientID(ctx context.Context, symbol string, quantityBTC float64, clientOrderID string) (*OrderResponse, error) {
	call := c.spot.RestApi.TradeAPI.NewOrder(ctx).
		Symbol(symbol).
		Side(spotmodels.NewOrderSideParameterBuy).
		Type(spotmodels.NewOrderTypeParameterMarket).
		Quantity(quantityBTC).
		NewOrderRespType(spotmodels.NewOrderNewOrderRespTypeParameterFull)
	if id := strings.TrimSpace(clientOrderID); id != "" {
		call = call.NewClientOrderId(id)
	}
	resp, err := call.Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("market buy", true, err)
	}
	return checkedBuyResponse(resp.Data, symbol, clientOrderID, quantityBTC)
}

// NormalizeLimitPrice rounds maxPrice DOWN to the symbol's PRICE_FILTER
// tickSize so an IOC limit buy never breaches the caller's price ceiling.
func NormalizeLimitPrice(maxPrice float64, f SymbolFilter) (float64, error) {
	if !(maxPrice > 0) || math.IsNaN(maxPrice) || math.IsInf(maxPrice, 0) {
		return 0, fmt.Errorf("binance: limit price must be positive")
	}
	if f.TickSize <= 0 {
		return math.Floor(maxPrice*1e8) / 1e8, nil
	}
	ticks := math.Floor((maxPrice + 1e-12) / f.TickSize)
	if ticks < 1 {
		return 0, fmt.Errorf("binance: limit price %.8f is below %s tickSize %.8f", maxPrice, f.Symbol, f.TickSize)
	}
	return math.Round(ticks*f.TickSize*1e8) / 1e8, nil
}

// LimitIOCBuyWithClientID places a LIMIT + IOC buy order capped at maxPrice so
// Binance's matching engine enforces the caller's maximum execution price even
// if the order book moves between the live-ask check and order submission.
func (c *Client) LimitIOCBuyWithClientID(ctx context.Context, symbol string, quantityBTC, maxPrice float64, clientOrderID string) (*OrderResponse, error) {
	if !(maxPrice > 0) || math.IsNaN(maxPrice) || math.IsInf(maxPrice, 0) {
		return nil, fmt.Errorf("binance: limit IOC buy requires a positive maxPrice")
	}
	call := c.spot.RestApi.TradeAPI.NewOrder(ctx).
		Symbol(symbol).
		Side(spotmodels.NewOrderSideParameterBuy).
		Type(spotmodels.NewOrderTypeParameterLimit).
		TimeInForce(spotmodels.NewOrderTimeInForceParameterIoc).
		Quantity(quantityBTC).
		Price(maxPrice).
		NewOrderRespType(spotmodels.NewOrderNewOrderRespTypeParameterFull)
	if id := strings.TrimSpace(clientOrderID); id != "" {
		call = call.NewClientOrderId(id)
	}
	resp, err := call.Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("limit ioc buy", true, err)
	}
	return checkedBuyResponse(resp.Data, symbol, clientOrderID, quantityBTC)
}

// QueryOrder retrieves a spot order by exchange orderId or origClientOrderId
// (GET /api/v3/order) and enriches filled orders with per-fill commission data
// from GET /api/v3/myTrades so BTC commissions are visible during recovery.
func (c *Client) QueryOrder(ctx context.Context, symbol, orderID, origClientOrderID string) (*OrderResponse, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	orderID = strings.TrimSpace(orderID)
	origClientOrderID = strings.TrimSpace(origClientOrderID)
	if orderID == "" && origClientOrderID == "" {
		return nil, fmt.Errorf("binance: order id or client order id is required")
	}
	call := c.spot.RestApi.AccountAPI.GetOrder(ctx).Symbol(sym)
	if orderID != "" {
		parsed, err := strconv.ParseInt(orderID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("binance: invalid spot order id %q: %w", orderID, err)
		}
		call = call.OrderId(parsed)
	} else {
		call = call.OrigClientOrderId(origClientOrderID)
	}
	resp, err := call.Execute()
	if err != nil {
		if isBinanceOrderNotFound(err) {
			return nil, fmt.Errorf("binance: spot order %q: %w", firstNonEmpty(orderID, origClientOrderID), ErrSpotOrderNotFound)
		}
		return nil, sharedbinance.WrapError("query order", false, err)
	}
	out := &OrderResponse{
		Symbol:              resp.Data.GetSymbol(),
		Side:                resp.Data.GetSide(),
		OrigQty:             resp.Data.GetOrigQty(),
		OrderID:             resp.Data.GetOrderId(),
		ClientOrderID:       resp.Data.GetClientOrderId(),
		Status:              resp.Data.GetStatus(),
		ExecutedQty:         resp.Data.GetExecutedQty(),
		CummulativeQuoteQty: resp.Data.GetCummulativeQuoteQty(),
	}
	if err := out.validateBuy(sym, orderID, origClientOrderID, 0); err != nil {
		return nil, err
	}
	if strings.EqualFold(out.Status, "FILLED") {
		tradesResp, tradesErr := c.spot.RestApi.AccountAPI.MyTrades(ctx).Symbol(sym).OrderId(out.OrderID).Execute()
		if tradesErr != nil {
			// Fail closed: silently dropping MyTrades would lose BTC-denominated
			// commission fills and cause downstream withdrawals to overshoot balance.
			return nil, sharedbinance.WrapError("query order fills", false, tradesErr)
		}
		fills := make([]OrderFill, 0, len(tradesResp.Data.Items))
		for _, tr := range tradesResp.Data.Items {
			if tr.GetSymbol() != sym || tr.GetOrderId() != out.OrderID || !tr.GetIsBuyer() || !tr.HasId() {
				return nil, fmt.Errorf("binance: spot fill identity mismatch for order %d", out.OrderID)
			}
			fills = append(fills, OrderFill{
				Price:           tr.GetPrice(),
				Qty:             tr.GetQty(),
				Commission:      tr.GetCommission(),
				CommissionAsset: tr.GetCommissionAsset(),
				TradeID:         tr.GetId(),
			})
		}
		out.Fills = fills
		if err := out.validateFills(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GetDepositHistory retrieves a deposit history.
func (c *Client) GetDepositHistory(ctx context.Context, params DepositHistoryParams) ([]DepositRecord, error) {
	call := c.wallet.RestApi.CapitalAPI.DepositHistory(ctx)
	if params.Coin != "" {
		call = call.Coin(params.Coin)
	}
	if params.Status != nil {
		call = call.Status(walletmodels.DepositHistoryStatusParameter(*params.Status))
	}
	if params.StartTime != nil {
		call = call.StartTime(params.StartTime.UnixMilli())
	}
	if params.EndTime != nil {
		call = call.EndTime(params.EndTime.UnixMilli())
	}
	if params.Offset != nil {
		call = call.Offset(int64(*params.Offset))
	}
	if params.Limit != nil {
		call = call.Limit(int64(*params.Limit))
	}
	if params.RecvWindow > 0 {
		call = call.RecvWindow(params.RecvWindow)
	}
	resp, err := call.Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("deposit history", false, err)
	}
	out := make([]DepositRecord, 0, len(resp.Data.Items))
	for _, row := range resp.Data.Items {
		unlock := ""
		if row.UnlockConfirm != nil {
			unlock = strconv.FormatInt(*row.UnlockConfirm, 10)
		}
		out = append(out, DepositRecord{
			ID:            row.GetId(),
			Amount:        row.GetAmount(),
			Coin:          row.GetCoin(),
			Network:       row.GetNetwork(),
			Status:        int(row.GetStatus()),
			Address:       row.GetAddress(),
			AddressTag:    row.GetAddressTag(),
			TxID:          row.GetTxId(),
			InsertTime:    row.GetInsertTime(),
			TransferType:  int(row.GetTransferType()),
			ConfirmTimes:  row.GetConfirmTimes(),
			UnlockConfirm: unlock,
		})
	}
	return out, nil
}

// GetWithdrawHistory retrieves a withdraw history.
func (c *Client) GetWithdrawHistory(ctx context.Context, params WithdrawHistoryParams) ([]WithdrawRecord, error) {
	call := c.wallet.RestApi.CapitalAPI.WithdrawHistory(ctx)
	if params.Coin != "" {
		call = call.Coin(params.Coin)
	}
	if params.WithdrawOrderID != "" {
		call = call.WithdrawOrderId(params.WithdrawOrderID)
	}
	if params.Status != nil {
		call = call.Status(int64(*params.Status))
	}
	if params.StartTime != nil {
		call = call.StartTime(params.StartTime.UnixMilli())
	}
	if params.EndTime != nil {
		call = call.EndTime(params.EndTime.UnixMilli())
	}
	if params.Offset != nil {
		call = call.Offset(int64(*params.Offset))
	}
	if params.Limit != nil {
		call = call.Limit(int64(*params.Limit))
	}
	if params.RecvWindow > 0 {
		call = call.RecvWindow(params.RecvWindow)
	}
	resp, err := call.Execute()
	if err != nil {
		return nil, sharedbinance.WrapError("withdraw history", false, err)
	}
	out := make([]WithdrawRecord, 0, len(resp.Data.Items))
	for _, row := range resp.Data.Items {
		out = append(out, WithdrawRecord{
			ID:              row.GetId(),
			Amount:          row.GetAmount(),
			TransactionFee:  row.GetTransactionFee(),
			Coin:            row.GetCoin(),
			Status:          int(row.GetStatus()),
			Address:         row.GetAddress(),
			ApplyTime:       row.GetApplyTime(),
			Network:         row.GetNetwork(),
			TransferType:    int(row.GetTransferType()),
			WithdrawOrderID: row.GetWithdrawOrderId(),
			TxID:            row.GetTxId(),
		})
	}
	return out, nil
}

// validateBuy binds both a submission response and a recovery lookup to
// the requested buy. A recovery caller checks the original quantity against
// its persisted intent before acting on the receipt.
func (o *OrderResponse) validateBuy(symbol, orderID, clientID string, requested float64) error {
	clientID = strings.TrimSpace(clientID)
	if o.Symbol != strings.ToUpper(strings.TrimSpace(symbol)) || o.Side != "BUY" ||
		o.OrderID <= 0 || (orderID != "" && strconv.FormatInt(o.OrderID, 10) != orderID) ||
		strings.TrimSpace(o.ClientOrderID) == "" || (clientID != "" && o.ClientOrderID != clientID) {
		return fmt.Errorf("binance: spot buy identity mismatch for %s (order %s, client %s)", symbol, orderID, clientID)
	}
	orig, err := strconv.ParseFloat(o.OrigQty, 64)
	if err != nil || !(orig > 0) || math.IsInf(orig, 0) || (requested != 0 && math.Abs(orig-requested) > 1e-12) {
		return fmt.Errorf("binance: spot buy original quantity mismatch")
	}
	switch o.Status {
	case "NEW", "PENDING_NEW", "PARTIALLY_FILLED", "CANCELED", "PENDING_CANCEL", "REJECTED", "EXPIRED", "EXPIRED_IN_MATCH":
		return nil
	case "FILLED":
		executed, err := strconv.ParseFloat(o.ExecutedQty, 64)
		if err != nil || executed != orig {
			return fmt.Errorf("binance: filled quantity differs from original buy")
		}
		return nil
	default:
		return fmt.Errorf("binance: unknown spot order status %q", o.Status)
	}
}

// A partial or duplicated trade history cannot prove spendable BTC.
func (o *OrderResponse) validateFills() error {
	if !strings.EqualFold(o.Status, "FILLED") {
		return nil
	}
	seen := make(map[int64]bool, len(o.Fills))
	var total float64
	for _, f := range o.Fills {
		qty, qerr := strconv.ParseFloat(f.Qty, 64)
		price, perr := strconv.ParseFloat(f.Price, 64)
		commission, cerr := strconv.ParseFloat(f.Commission, 64)
		if qerr != nil || perr != nil || cerr != nil || !(qty > 0) || !(price > 0) || math.IsInf(price*qty, 0) ||
			!(commission >= 0) || math.IsInf(commission, 0) || strings.TrimSpace(f.CommissionAsset) == "" ||
			f.TradeID < 0 || seen[f.TradeID] {
			return fmt.Errorf("binance: invalid or duplicate spot fill for order %d", o.OrderID)
		}
		seen[f.TradeID] = true
		total += qty
	}
	executed, _ := strconv.ParseFloat(o.ExecutedQty, 64)
	if len(o.Fills) == 0 || math.Abs(total-executed) > 1e-12 {
		return fmt.Errorf("binance: incomplete spot fills for order %d", o.OrderID)
	}
	return nil
}

func checkedBuyResponse(data spotmodels.NewOrderResponse, symbol, clientID string, quantity float64) (*OrderResponse, error) {
	fills := make([]OrderFill, 0, len(data.Fills))
	for _, fill := range data.Fills {
		if !fill.HasTradeId() {
			return nil, fmt.Errorf("binance: missing spot trade id")
		}
		fills = append(fills, OrderFill{
			Price:           fill.GetPrice(),
			Qty:             fill.GetQty(),
			Commission:      fill.GetCommission(),
			CommissionAsset: fill.GetCommissionAsset(),
			TradeID:         fill.GetTradeId(),
		})
	}
	out := &OrderResponse{
		Symbol:              data.GetSymbol(),
		Side:                data.GetSide(),
		OrigQty:             data.GetOrigQty(),
		OrderID:             data.GetOrderId(),
		ClientOrderID:       data.GetClientOrderId(),
		Status:              data.GetStatus(),
		ExecutedQty:         data.GetExecutedQty(),
		CummulativeQuoteQty: data.GetCummulativeQuoteQty(),
		Fills:               fills,
	}
	if err := out.validateBuy(symbol, "", clientID, quantity); err != nil {
		return nil, err
	}
	if err := out.validateFills(); err != nil {
		return nil, err
	}
	return out, nil
}
