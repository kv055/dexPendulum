package coinbase

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"commons/coinbaseauth"
	"dexTakerController/internal/exchangeconnectors/cex"
	"github.com/google/uuid"
)

const (
	defaultBaseURL        = "https://api.coinbase.com"
	requestHost           = "api.coinbase.com"
	productFilterCacheTTL = 15 * time.Minute
)

// ErrSpotOrderNotFound is returned by QueryOrderByClientID when Coinbase
// historical orders contain no match for the requested client order id.
var ErrSpotOrderNotFound = errors.New("coinbase spot order not found")

// ProductFilter holds trading status and increment/minimum rules for a Coinbase
// Advanced Trade spot product from GET /api/v3/brokerage/products/{product_id}.
type ProductFilter struct {
	ProductID       string
	Status          string
	TradingDisabled bool
	CancelOnly      bool
	BaseIncrement   float64
	QuoteIncrement  float64
	BaseMinSize     float64
	BaseMaxSize     float64
	QuoteMinSize    float64
	Price           float64
}

type cachedProductFilter struct {
	filter    ProductFilter
	fetchedAt time.Time
}

// Client represents a client.
type Client struct {
	baseURL    string
	keyName    string
	privateKey string
	httpClient *http.Client
	productMu  sync.Mutex
	products   map[string]cachedProductFilter
}

// NewClient creates a client.
func NewClient(baseURL, keyName, privateKey string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		keyName:    keyName,
		privateKey: privateKey,
		httpClient: &http.Client{Timeout: 20 * time.Second},
	}
}

// AccountAmount is a currency amount from the Coinbase API.
type AccountAmount struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

// Account is a Coinbase Advanced Trade account row.
type Account struct {
	UUID             string        `json:"uuid"`
	Name             string        `json:"name"`
	Currency         string        `json:"currency"`
	AvailableBalance AccountAmount `json:"available_balance"`
	Hold             AccountAmount `json:"hold"`
	Type             string        `json:"type"`
	Active           bool          `json:"active"`
}

// DepositAddress is a Coinbase wallet deposit address.
type DepositAddress struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Network string `json:"network"`
}

// Transaction is the subset of a Coinbase App transaction used for withdrawal
// recovery and actual network-fee observation.
type Transaction struct {
	ID        string        `json:"id"`
	Status    string        `json:"status"`
	Type      string        `json:"type"`
	CreatedAt string        `json:"created_at"`
	UpdatedAt string        `json:"updated_at"`
	Amount    AccountAmount `json:"amount"`
	Idem      string        `json:"idem"`
	To        struct {
		Address string `json:"address"`
	} `json:"to"`
	Network struct {
		Status         string        `json:"status"`
		Hash           string        `json:"hash"`
		TransactionFee AccountAmount `json:"transaction_fee"`
	} `json:"network"`
}

// SendMoneyRequest describes a Coinbase App on-chain send to an owned wallet.
type SendMoneyRequest struct {
	To                 string
	AmountBTC          string
	IdempotencyKey     string
	BeneficiaryName    string
	BeneficiaryCountry string
}

// SendMoney submits an idempotent Bitcoin-network transfer from the primary BTC
// account. The travel-rule declaration is deliberately fixed to the operator's
// own self-hosted wallet; callers supply only the configured identity fields.
func (c *Client) SendMoney(ctx context.Context, input SendMoneyRequest) (*Transaction, error) {
	accountID, err := c.resolveBTCAccountID(ctx)
	if err != nil {
		return nil, cex.NotSent(err)
	}
	if strings.TrimSpace(accountID) == "" {
		return nil, cex.NotSent(fmt.Errorf("coinbase: BTC account not found"))
	}
	idem := strings.TrimSpace(input.IdempotencyKey)
	if _, err := uuid.Parse(idem); err != nil {
		return nil, cex.NotSent(fmt.Errorf("coinbase: idempotency key must be a UUID: %w", err))
	}
	payload := map[string]any{
		"type": "send", "to": strings.TrimSpace(input.To), "amount": input.AmountBTC,
		"currency": "BTC", "idem": strings.ToLower(idem), "network": "bitcoin",
		"travel_rule_data": map[string]string{
			"beneficiary_name":        strings.TrimSpace(input.BeneficiaryName),
			"beneficiary_wallet_type": "WALLET_TYPE_SELF_HOSTED",
			"beneficiary_country":     strings.ToUpper(strings.TrimSpace(input.BeneficiaryCountry)),
			"is_self":                 "IS_SELF_TRUE",
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("coinbase: encode send payload: %w", err)
	}
	var response struct {
		Data Transaction `json:"data"`
	}
	path := "/v2/accounts/" + url.PathEscape(accountID) + "/transactions"
	if err := c.getJSON(ctx, http.MethodPost, path, strings.NewReader(string(body)), &response); err != nil {
		return nil, err
	}
	if strings.TrimSpace(response.Data.ID) == "" {
		return nil, fmt.Errorf("coinbase: send response did not contain a transaction id")
	}
	response.Data.Idem = strings.ToLower(idem)
	return &response.Data, nil
}

// ShowTransaction fetches one Coinbase App transaction by exchange id.
func (c *Client) ShowTransaction(ctx context.Context, transactionID string) (*Transaction, error) {
	accountID, err := c.resolveBTCAccountID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Data Transaction `json:"data"`
	}
	path := "/v2/accounts/" + url.PathEscape(accountID) + "/transactions/" + url.PathEscape(strings.TrimSpace(transactionID))
	if err := c.getJSON(ctx, http.MethodGet, path, nil, &response); err != nil {
		return nil, err
	}
	return &response.Data, nil
}

// ListTransactions returns at most limit recent BTC account transactions.
func (c *Client) ListTransactions(ctx context.Context, limit int) ([]Transaction, error) {
	accountID, err := c.resolveBTCAccountID(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	var response struct {
		Data []Transaction `json:"data"`
	}
	path := "/v2/accounts/" + url.PathEscape(accountID) + "/transactions?limit=" + strconv.Itoa(limit)
	if err := c.getJSON(ctx, http.MethodGet, path, nil, &response); err != nil {
		return nil, err
	}
	return response.Data, nil
}

// KeyPermissions reports Coinbase CDP API key capabilities.
type KeyPermissions struct {
	// CanView reports whether the key can view account data.
	CanView bool `json:"can_view"`
	// CanTrade reports whether the key can place trades.
	CanTrade bool `json:"can_trade"`
	// CanTransfer reports whether the key can transfer funds.
	CanTransfer bool `json:"can_transfer"`
}

// KeyPermissions retrieves Coinbase key permissions.
func (c *Client) KeyPermissions(ctx context.Context) (*KeyPermissions, error) {
	var permissions KeyPermissions
	if err := c.getJSON(ctx, http.MethodGet, "/api/v3/brokerage/key_permissions", nil, &permissions); err != nil {
		return nil, err
	}
	return &permissions, nil
}

// ListAccounts returns all Advanced Trade accounts for the API key.
func (c *Client) ListAccounts(ctx context.Context) ([]Account, error) {
	accounts := make([]Account, 0)
	cursor := ""
	for {
		path := "/api/v3/brokerage/accounts?limit=250"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var page struct {
			Accounts []Account `json:"accounts"`
			HasNext  bool      `json:"has_next"`
			Cursor   string    `json:"cursor"`
		}
		if err := c.getJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		accounts = append(accounts, page.Accounts...)
		if !page.HasNext || strings.TrimSpace(page.Cursor) == "" {
			break
		}
		cursor = page.Cursor
	}
	return accounts, nil
}

// BTCDepositAddresses returns on-chain BTC deposit addresses for the account.
func (c *Client) BTCDepositAddresses(ctx context.Context) ([]DepositAddress, error) {
	btcAccountID, err := c.resolveBTCAccountID(ctx)
	if err != nil {
		return nil, err
	}
	if btcAccountID == "" {
		return []DepositAddress{}, nil
	}

	path := "/v2/accounts/" + url.PathEscape(btcAccountID) + "/addresses"
	var listed struct {
		Data []DepositAddress `json:"data"`
	}
	if err := c.getJSON(ctx, http.MethodGet, path, nil, &listed); err == nil {
		addresses := filterCoinbaseBTCAddresses(listed.Data)
		if len(addresses) > 0 {
			return addresses, nil
		}
	}

	var created struct {
		Data DepositAddress `json:"data"`
	}
	if err := c.getJSON(ctx, http.MethodPost, path, strings.NewReader("{}"), &created); err != nil {
		return nil, err
	}
	if strings.TrimSpace(created.Data.Address) == "" {
		return nil, fmt.Errorf("coinbase: deposit address response was empty")
	}
	return []DepositAddress{created.Data}, nil
}

// resolveBTCAccountID finds a Coinbase BTC wallet id via Advanced Trade accounts,
// the Coinbase App account list, or the primary-currency shortcut GET /v2/accounts/BTC.
func (c *Client) resolveBTCAccountID(ctx context.Context) (string, error) {
	accounts, err := c.ListAccounts(ctx)
	if err != nil {
		return "", err
	}
	if id := findBTCAccountID(accounts); id != "" {
		return id, nil
	}
	if id, err := c.findV2BTCAccountID(ctx); err != nil {
		return "", err
	} else if id != "" {
		return id, nil
	}
	return c.findV2PrimaryBTCAccountID(ctx)
}

func findBTCAccountID(accounts []Account) string {
	for _, account := range accounts {
		if !strings.EqualFold(strings.TrimSpace(account.Currency), "BTC") {
			continue
		}
		if id := strings.TrimSpace(account.UUID); id != "" {
			return id
		}
	}
	return ""
}

func (c *Client) findV2BTCAccountID(ctx context.Context) (string, error) {
	path := "/v2/accounts?limit=100"
	for {
		var listed struct {
			Data []struct {
				ID       string `json:"id"`
				Currency struct {
					Code string `json:"code"`
				} `json:"currency"`
			} `json:"data"`
			Pagination struct {
				NextURI string `json:"next_uri"`
			} `json:"pagination"`
		}
		if err := c.getJSON(ctx, http.MethodGet, path, nil, &listed); err != nil {
			return "", err
		}
		for _, account := range listed.Data {
			if strings.EqualFold(strings.TrimSpace(account.Currency.Code), "BTC") {
				if id := strings.TrimSpace(account.ID); id != "" {
					return id, nil
				}
			}
		}
		next := strings.TrimSpace(listed.Pagination.NextURI)
		if next == "" {
			return "", nil
		}
		if strings.HasPrefix(next, "http://") || strings.HasPrefix(next, "https://") {
			u, err := url.Parse(next)
			if err != nil {
				return "", fmt.Errorf("coinbase: parse v2 accounts next_uri: %w", err)
			}
			path = u.RequestURI()
		} else {
			path = next
		}
	}
}

// findV2PrimaryBTCAccountID uses Coinbase App's currency-id shortcut
// (GET /v2/accounts/BTC) which resolves the primary BTC wallet even when it is
// missing from a truncated account list.
func (c *Client) findV2PrimaryBTCAccountID(ctx context.Context) (string, error) {
	var shown struct {
		Data struct {
			ID       string `json:"id"`
			Currency struct {
				Code string `json:"code"`
			} `json:"currency"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, http.MethodGet, "/v2/accounts/BTC", nil, &shown); err != nil {
		// No BTC wallet yet (or App API unavailable for this key) — not a hard failure.
		if isCoinbaseNotFound(err) {
			return "", nil
		}
		return "", err
	}
	if !strings.EqualFold(strings.TrimSpace(shown.Data.Currency.Code), "BTC") {
		return "", nil
	}
	return strings.TrimSpace(shown.Data.ID), nil
}

func isCoinbaseNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 404") || strings.Contains(msg, "HTTP 400")
}

func filterCoinbaseBTCAddresses(addresses []DepositAddress) []DepositAddress {
	out := make([]DepositAddress, 0, len(addresses))
	for _, row := range addresses {
		if strings.TrimSpace(row.Address) == "" {
			continue
		}
		out = append(out, row)
	}
	return out
}

// OrderResult is the result of a Coinbase Advanced Trade create-order call.
type OrderResult struct {
	// Success reports whether the order was accepted.
	Success bool `json:"success"`
	// SuccessResponse carries the accepted order identifiers.
	SuccessResponse struct {
		OrderID   string `json:"order_id"`
		ProductID string `json:"product_id"`
		Side      string `json:"side"`
	} `json:"success_response"`
	// ErrorResponse carries the rejection reason when Success is false.
	ErrorResponse struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	} `json:"error_response"`
}

// GetProduct fetches (and caches for 15 minutes) trading status and size/price
// increments for productID from GET /api/v3/brokerage/products/{product_id}.
func (c *Client) GetProduct(ctx context.Context, productID string) (ProductFilter, error) {
	pid := strings.ToUpper(strings.TrimSpace(productID))
	if pid == "" {
		return ProductFilter{}, fmt.Errorf("coinbase: product_id is required")
	}
	c.productMu.Lock()
	if cached, ok := c.products[pid]; ok && time.Since(cached.fetchedAt) < productFilterCacheTTL {
		c.productMu.Unlock()
		return cached.filter, nil
	}
	c.productMu.Unlock()

	var raw struct {
		ProductID       string `json:"product_id"`
		Status          string `json:"status"`
		TradingDisabled bool   `json:"trading_disabled"`
		CancelOnly      bool   `json:"cancel_only"`
		BaseIncrement   string `json:"base_increment"`
		QuoteIncrement  string `json:"quote_increment"`
		BaseMinSize     string `json:"base_min_size"`
		BaseMaxSize     string `json:"base_max_size"`
		QuoteMinSize    string `json:"quote_min_size"`
		Price           string `json:"price"`
	}
	if err := c.getJSON(ctx, http.MethodGet, "/api/v3/brokerage/products/"+url.PathEscape(pid), nil, &raw); err != nil {
		return ProductFilter{}, err
	}
	f := ProductFilter{
		ProductID:       strings.TrimSpace(raw.ProductID),
		Status:          strings.TrimSpace(raw.Status),
		TradingDisabled: raw.TradingDisabled,
		CancelOnly:      raw.CancelOnly,
	}
	if f.ProductID == "" {
		f.ProductID = pid
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw.BaseIncrement), 64); err == nil && v > 0 {
		f.BaseIncrement = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw.QuoteIncrement), 64); err == nil && v > 0 {
		f.QuoteIncrement = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw.BaseMinSize), 64); err == nil && v > 0 {
		f.BaseMinSize = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw.BaseMaxSize), 64); err == nil && v > 0 {
		f.BaseMaxSize = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw.QuoteMinSize), 64); err == nil && v > 0 {
		f.QuoteMinSize = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw.Price), 64); err == nil && v > 0 {
		f.Price = v
	}

	c.productMu.Lock()
	if c.products == nil {
		c.products = make(map[string]cachedProductFilter)
	}
	c.products[pid] = cachedProductFilter{filter: f, fetchedAt: time.Now()}
	c.productMu.Unlock()
	return f, nil
}

// NormalizeOrderQty validates product trading status and rounds qty UP to
// base_increment so downstream funding/refill is never short.
func NormalizeOrderQty(qty float64, f ProductFilter) (float64, error) {
	if !(qty > 0) || math.IsNaN(qty) || math.IsInf(qty, 0) {
		return 0, fmt.Errorf("coinbase: order quantity must be positive")
	}
	if f.TradingDisabled || f.CancelOnly || (f.Status != "" && !strings.EqualFold(strings.TrimSpace(f.Status), "online")) {
		return 0, fmt.Errorf("coinbase: product %s is not tradeable (status=%s disabled=%v cancel_only=%v)", f.ProductID, f.Status, f.TradingDisabled, f.CancelOnly)
	}
	step := f.BaseIncrement
	if step <= 0 {
		step = cex.Satoshi
	}
	normalized := cex.RoundUpToStep(qty, step)
	if f.BaseMinSize > 0 && normalized < f.BaseMinSize {
		return 0, fmt.Errorf("%w: coinbase: quantity %.8f BTC is below %s base_min_size %.8f", cex.ErrBelowMinimum, normalized, f.ProductID, f.BaseMinSize)
	}
	if f.BaseMaxSize > 0 && normalized > f.BaseMaxSize {
		return 0, fmt.Errorf("coinbase: quantity %.8f BTC exceeds %s base_max_size %.8f", normalized, f.ProductID, f.BaseMaxSize)
	}
	return normalized, nil
}

// NormalizeLimitPrice rounds maxPrice DOWN to quote_increment so a limit IOC
// buy never breaches the caller's price ceiling.
func NormalizeLimitPrice(maxPrice float64, f ProductFilter) (float64, error) {
	if !(maxPrice > 0) || math.IsNaN(maxPrice) || math.IsInf(maxPrice, 0) {
		return 0, fmt.Errorf("coinbase: limit price must be positive")
	}
	tick := f.QuoteIncrement
	if tick <= 0 {
		tick = 0.01
	}
	price := cex.RoundDownToStep(maxPrice, tick)
	if price <= 0 {
		return 0, fmt.Errorf("coinbase: limit price %.8f is below %s quote_increment %.8f", maxPrice, f.ProductID, tick)
	}
	return price, nil
}

// BestAsk returns the live top-of-book ask price for productID from
// GET /api/v3/brokerage/best_bid_ask.
func (c *Client) BestAsk(ctx context.Context, productID string) (float64, error) {
	pid := strings.ToUpper(strings.TrimSpace(productID))
	if pid == "" {
		return 0, fmt.Errorf("coinbase: product_id is required")
	}
	var resp struct {
		Pricebooks []struct {
			ProductID string `json:"product_id"`
			Asks      []struct {
				Price string `json:"price"`
			} `json:"asks"`
		} `json:"pricebooks"`
	}
	path := "/api/v3/brokerage/best_bid_ask?product_ids=" + url.QueryEscape(pid)
	if err := c.getJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return 0, err
	}
	for _, book := range resp.Pricebooks {
		if !strings.EqualFold(strings.TrimSpace(book.ProductID), pid) || len(book.Asks) == 0 {
			continue
		}
		ask, err := strconv.ParseFloat(strings.TrimSpace(book.Asks[0].Price), 64)
		if err != nil || !(ask > 0) || math.IsNaN(ask) || math.IsInf(ask, 0) {
			return 0, fmt.Errorf("coinbase: invalid best ask price %q for %s", book.Asks[0].Price, pid)
		}
		return ask, nil
	}
	return 0, fmt.Errorf("coinbase: no ask liquidity reported for %s", pid)
}

// MarketBuy places a market IOC buy order for baseSizeBTC of the base asset on
// productID (e.g. "BTC-EUR").
func (c *Client) MarketBuy(ctx context.Context, productID string, baseSizeBTC float64) (*OrderResult, error) {
	return c.BuyWithOptions(ctx, productID, baseSizeBTC, 0, "")
}

// BuyWithOptions places an IOC buy order on productID using a deterministic
// clientOrderID when supplied. When maxPrice > 0, it submits limit_limit_ioc
// capped at maxPrice so Coinbase's matching engine enforces the max execution price.
func (c *Client) BuyWithOptions(ctx context.Context, productID string, baseSizeBTC, maxPrice float64, clientOrderID string) (*OrderResult, error) {
	cid := strings.TrimSpace(clientOrderID)
	if cid == "" {
		cid = randomHex(16)
	}
	orderConfig := map[string]any{
		"market_market_ioc": map[string]any{
			"base_size": strconv.FormatFloat(baseSizeBTC, 'f', -1, 64),
		},
	}
	if maxPrice > 0 {
		orderConfig = map[string]any{
			"limit_limit_ioc": map[string]any{
				"base_size":   strconv.FormatFloat(baseSizeBTC, 'f', -1, 64),
				"limit_price": strconv.FormatFloat(maxPrice, 'f', -1, 64),
			},
		}
	}
	payload := map[string]any{
		"client_order_id":     cid,
		"product_id":          productID,
		"side":                "BUY",
		"order_configuration": orderConfig,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("coinbase: encode order payload: %w", err)
	}

	var resp OrderResult
	if err := c.getJSON(ctx, http.MethodPost, "/api/v3/brokerage/orders", strings.NewReader(string(body)), &resp); err != nil {
		return nil, err
	}
	if !resp.Success {
		reason := strings.TrimSpace(resp.ErrorResponse.Message)
		if reason == "" {
			reason = strings.TrimSpace(resp.ErrorResponse.Error)
		}
		if reason == "" {
			reason = "order rejected"
		}
		// Coinbase documents success=false as "the order was not created".
		return &resp, cex.Refused(fmt.Errorf("coinbase: buy rejected: %s", strings.TrimSpace(reason+" "+resp.ErrorResponse.Error)))
	}
	return &resp, nil
}

// Order is a Coinbase Advanced Trade order resource, as returned by GetOrder.
type Order struct {
	// OrderID is the exchange-assigned order id.
	OrderID string `json:"order_id"`
	// ClientOrderID is the caller-supplied idempotency key.
	ClientOrderID string `json:"client_order_id"`
	// Status is the order status: "OPEN", "FILLED", "CANCELLED", "EXPIRED", "FAILED".
	Status string `json:"status"`
	// AverageFilledPrice is the volume-weighted average fill price, as a decimal string.
	AverageFilledPrice string `json:"average_filled_price"`
	// FilledSize is the filled base-asset (BTC) quantity, as a decimal string.
	FilledSize string `json:"filled_size"`
	// TotalFees is the total fee charged, in quote currency, as a decimal string.
	TotalFees string `json:"total_fees"`
	// NumberOfFills is the number of fills that made up the order, as a decimal string.
	NumberOfFills string `json:"number_of_fills"`
}

// GetOrder retrieves the current status and fill details for a single order.
func (c *Client) GetOrder(ctx context.Context, orderID string) (*Order, error) {
	var resp struct {
		Order Order `json:"order"`
	}
	if err := c.getJSON(ctx, http.MethodGet, "/api/v3/brokerage/orders/historical/"+url.PathEscape(orderID), nil, &resp); err != nil {
		return nil, err
	}
	return &resp.Order, nil
}

// QueryOrderByClientID searches recent Advanced Trade orders for productID
// matching clientOrderID so timed-out Coinbase buys can be reconciled by id.
func (c *Client) QueryOrderByClientID(ctx context.Context, productID, clientOrderID string) (*Order, error) {
	want := strings.TrimSpace(clientOrderID)
	if want == "" {
		return nil, fmt.Errorf("coinbase: client order id is required")
	}
	path := "/api/v3/brokerage/orders/historical/batch?limit=50"
	if pid := strings.ToUpper(strings.TrimSpace(productID)); pid != "" {
		path += "&product_id=" + url.QueryEscape(pid)
	}
	var resp struct {
		Orders []Order `json:"orders"`
	}
	if err := c.getJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	for i := range resp.Orders {
		if strings.EqualFold(strings.TrimSpace(resp.Orders[i].ClientOrderID), want) {
			order := resp.Orders[i]
			return &order, nil
		}
	}
	return nil, fmt.Errorf("coinbase: spot order %q: %w", want, ErrSpotOrderNotFound)
}

func (c *Client) getJSON(ctx context.Context, method, path string, body io.Reader, dest any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	signPath := path
	if idx := strings.Index(path, "?"); idx >= 0 {
		signPath = path[:idx]
	}
	token, err := c.buildJWT(method, signPath)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("coinbase: %s %s failed: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("coinbase: reading response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := fmt.Errorf("coinbase: %s %s returned HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
		if method == http.MethodPost && cex.RefusedStatus(resp.StatusCode) {
			err = cex.Refused(err)
		}
		return err
	}
	if dest == nil {
		return nil
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return fmt.Errorf("coinbase: decode %s response: %w", path, err)
	}
	return nil
}

func (c *Client) buildJWT(method, path string) (string, error) {
	return coinbaseauth.BuildJWT(c.keyName, c.privateKey, method, requestHost, path)
}

var coinbaseWithdrawalNamespace = uuid.MustParse("a8c86aec-04cc-5c2f-955f-6fb39cc38535")

// StableIdempotencyKey maps a trade database identifier to Coinbase's required
// UUID idempotency key. Repeating the same trade input produces the same UUID.
func StableIdempotencyKey(tradeID string) string {
	return uuid.NewSHA1(coinbaseWithdrawalNamespace, []byte(strings.TrimSpace(tradeID))).String()
}

func randomHex(size int) string {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
