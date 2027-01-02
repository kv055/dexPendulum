package cexaccount

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"commons/hedge"
	"commons/mmcapabilities"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/cex"
	"dexTakerController/internal/exchangeconnectors/cex/binance"
	"dexTakerController/internal/exchangeconnectors/cex/coinbase"
	"dexTakerController/internal/exchangeconnectors/cex/kraken"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
	"github.com/cenkalti/backoff/v5"
)

// Repository loads account credentials for CEX operations.
type Repository interface {
	GetActiveAPIKeysForProvider(ctx context.Context, provider string) ([]db.APIKey, error)
	GetTransactionsByCEX(cexName string) ([]db.Transaction, error)
}

type coinbaseBeneficiaryRepository interface {
	GetWithdrawalBeneficiary(ctx context.Context) (name, country string, err error)
}

type primaryWalletRepository interface {
	GetPrimaryWalletAddress() (*db.WalletAddress, error)
}

type capabilityStateReader interface {
	State(context.Context, string) (mmcapabilities.ProviderState, error)
}

// Service fetches live CEX account data for the trading UI.
type Service struct {
	repo            Repository
	cfg             Config
	preTradeChecker pretrade.Checker
	lnd             *lnd.Client
	capabilities    capabilityStateReader
}

// WithCapabilities attaches the central provider policy store used to resolve
// the operator's selected per-CEX futures hedge instrument.
func (s *Service) WithCapabilities(c capabilityStateReader) *Service {
	s.capabilities = c
	return s
}

// ActiveHedgeInstrument resolves the operator's configured futures hedge
// instrument for venue (e.g. BTCUSDT vs BTCUSDC on Binance, PF_XBTUSD vs
// PF_XBTEUR on Kraken), falling back to the venue default when unset.
func (s *Service) ActiveHedgeInstrument(ctx context.Context, venue string) string {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if s.capabilities != nil {
		if provider, ok := mmcapabilities.ProviderForHedgeVenue(venue); ok {
			if state, err := s.capabilities.State(ctx, provider.ID); err == nil {
				if inst, normErr := hedge.NormalizeInstrument(hedge.Venue(venue), state.ActiveHedgeInstrument); normErr == nil && inst.Symbol != "" {
					return inst.Symbol
				}
			}
		}
	}
	return hedge.DefaultInstrument(hedge.Venue(venue))
}

// WithPreTradeChecker attaches the policy checker used by PreTradeCheck.
func (s *Service) WithPreTradeChecker(c pretrade.Checker) *Service {
	s.preTradeChecker = c
	return s
}

// WithBidChecker is kept as a compatibility shim for the current wiring. The
// checker contract itself now lives in internal/pretrade.
func (s *Service) WithBidChecker(c *BidChecker) *Service {
	return s.WithPreTradeChecker(c)
}

// WithLND attaches the LND wallet client used by the withdrawal methods.
func (s *Service) WithLND(c *lnd.Client) *Service {
	s.lnd = c
	return s
}

// NewService creates a CEX account service.
func NewService(repo Repository, cfg Config) *Service {
	return &Service{repo: repo, cfg: cfg}
}

// DepositAddress is a deposit destination on a CEX.
type DepositAddress struct {
	Asset   string `json:"asset"`
	Network string `json:"network"`
	Address string `json:"address"`
	Tag     string `json:"tag,omitempty"`
	Method  string `json:"method,omitempty"`
}

// WithdrawalAddress is a saved (whitelisted) withdrawal destination on a CEX.
type WithdrawalAddress struct {
	Asset       string `json:"asset"`
	Network     string `json:"network"`
	Address     string `json:"address"`
	Tag         string `json:"tag,omitempty"`
	Label       string `json:"label,omitempty"`
	Whitelisted bool   `json:"whitelisted,omitempty"`
}

// AssetBalance is a single asset balance entry.
type AssetBalance struct {
	Asset     string  `json:"asset"`
	Available float64 `json:"available"`
	Total     float64 `json:"total"`
	USDValue  float64 `json:"usd_value,omitempty"`
}

// BalancesResponse groups the legacy BTC/fiat views and the complete spot-wallet
// inventory. Assets keeps every non-zero asset returned by the exchange so
// callers that need an account inventory do not have to infer it from Fiat.
type BalancesResponse struct {
	Bitcoin *AssetBalance  `json:"bitcoin,omitempty"`
	Fiat    []AssetBalance `json:"fiat"`
	Assets  []AssetBalance `json:"assets"`
	Source  string         `json:"source"`
}

// HedgePosition is a hedge position linked to an MM transaction.
type HedgePosition struct {
	TransactionID uint            `json:"transaction_id"`
	Status        string          `json:"status"`
	Direction     string          `json:"direction"`
	Venue         string          `json:"venue,omitempty"`
	Instrument    string          `json:"instrument,omitempty"`
	SizeBTC       float64         `json:"size_btc,omitempty"`
	Fee           float64         `json:"fee,omitempty"`
	OpenedAt      string          `json:"opened_at,omitempty"`
	ClosedAt      string          `json:"closed_at,omitempty"`
	OpenDetails   json.RawMessage `json:"open_details,omitempty"`
	CloseDetails  json.RawMessage `json:"close_details,omitempty"`
}

// HedgePositionsResponse lists active and closed hedge positions.
type HedgePositionsResponse struct {
	Active []HedgePosition `json:"active"`
	Past   []HedgePosition `json:"past"`
}

// SpotOrderResult is the normalized result of a market-buy order placed on a CEX.
type SpotOrderResult struct {
	Provider      string           `json:"provider"`
	Pair          string           `json:"pair"`
	Side          string           `json:"side"`
	RequestedBTC  float64          `json:"requested_btc"`
	OrderID       string           `json:"order_id"`
	ClientOrderID string           `json:"client_order_id,omitempty"`
	Status        string           `json:"status"`
	SubmittedAt   string           `json:"submitted_at"`
	Execution     *ExecutionDetail `json:"execution,omitempty"`
	Raw           json.RawMessage  `json:"raw,omitempty"`
}

// FeeLine is one normalized fee line item, aggregated by asset.
type FeeLine struct {
	Asset  string  `json:"asset"`  // e.g. "EUR", "USD", "BNB"
	Amount float64 `json:"amount"` // always in Asset units
}

// FeeInCurrency totals the spot fill's fee lines denominated in the given currency
// (the trade's quote/fiat currency). Fees paid in a divergent asset (e.g. Binance's
// BNB fee-discount program) are not converted and are excluded — the full breakdown
// stays in Execution.Fees / the cex_transaction_details JSON.
func (r *SpotOrderResult) FeeInCurrency(currency string) float64 {
	if r == nil || r.Execution == nil {
		return 0
	}
	currency = strings.TrimSpace(currency)
	var total float64
	for _, fee := range r.Execution.Fees {
		if strings.EqualFold(strings.TrimSpace(fee.Asset), currency) {
			total += fee.Amount
		}
	}
	return total
}

// ExecutionDetail is the normalized fill/cost/fee summary for a market-buy order,
// translated from each exchange's native response. AverageRate and FilledFiat are
// always expressed in the trade's quote currency (fiatCurrency). Fees are reported
// separately rather than netted into FilledFiat, since the fee asset can diverge
// from the quote currency (e.g. Binance's BNB fee-discount program).
type ExecutionDetail struct {
	// FilledBTC is the executed base-asset (BTC) quantity.
	FilledBTC float64 `json:"filled_btc"`
	// AverageRate is the volume-weighted average fill price, quote currency per BTC.
	AverageRate float64 `json:"average_rate"`
	// FilledFiat is the total quote-currency cost of the fill (pre-fee).
	FilledFiat float64 `json:"filled_fiat"`
	// Fees lists fee line items, summed by asset. Empty if the exchange reported no fee.
	Fees []FeeLine `json:"fees,omitempty"`
	// OrderStatus is the exchange's order status, normalized to one of: "filled",
	// "partially_filled", "open", "canceled", "expired", "unknown".
	OrderStatus string `json:"order_status"`
	// PollIncomplete is true when the bounded wait for a terminal order status was
	// exhausted (or the status lookup itself failed) before fill data could be
	// confirmed. The fields above are then best-effort/last-seen, not authoritative.
	PollIncomplete bool `json:"poll_incomplete,omitempty"`
}

// SpotTrade is a spot market fill from the exchange connector.
type SpotTrade struct {
	TradeID     string  `json:"trade_id"`
	TradingPair string  `json:"trading_pair"`
	TradeType   string  `json:"trade_type"`
	Price       float64 `json:"price"`
	Amount      float64 `json:"amount"`
	Fee         float64 `json:"fee"`
	FeeAsset    string  `json:"fee_asset,omitempty"`
	Timestamp   string  `json:"timestamp"`
}

// DepositAddresses returns BTC deposit addresses for the provider.
func (s *Service) DepositAddresses(ctx context.Context, rawProvider string) ([]DepositAddress, error) {
	provider, key, err := s.spotAPIKeyFor(ctx, rawProvider, PermFetchDepositAddress)
	if err != nil {
		return nil, err
	}

	switch strings.ToLower(provider) {
	case "kraken":
		client := kraken.NewClient(s.cfg.KrakenBaseURL, key.APIKey, key.APISecret)
		methods, err := client.GetDepositMethods(ctx, "XBT")
		if err != nil {
			return nil, err
		}
		if len(methods) == 0 {
			return nil, fmt.Errorf("kraken: no deposit methods available for XBT")
		}
		addresses := make([]DepositAddress, 0, len(methods))
		seen := map[string]struct{}{}
		for _, method := range methods {
			rows, err := client.GetDepositAddresses(ctx, "XBT", method.Method, false)
			if err != nil || len(rows) == 0 {
				continue
			}
			for _, row := range rows {
				if row.Address == "" {
					continue
				}
				if _, ok := seen[row.Address]; ok {
					continue
				}
				seen[row.Address] = struct{}{}
				addresses = append(addresses, DepositAddress{
					Asset:   "BTC",
					Network: method.Method,
					Address: row.Address,
					Method:  method.Method,
				})
			}
		}
		if len(addresses) == 0 {
			return nil, fmt.Errorf("kraken: no deposit addresses returned for XBT")
		}
		return addresses, nil
	case "binance":
		client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
		resp, err := client.GetDepositAddress(ctx, "BTC", "BTC")
		if err != nil {
			return nil, err
		}
		return []DepositAddress{{
			Asset:   "BTC",
			Network: "BTC",
			Address: resp.Address,
			Tag:     resp.Tag,
		}}, nil
	case "coinbase":
		client := coinbase.NewClient(s.cfg.CoinbaseBaseURL, key.APIKey, key.APISecret)
		rows, err := client.BTCDepositAddresses(ctx)
		if err != nil {
			return nil, err
		}
		addresses := make([]DepositAddress, 0, len(rows))
		for _, row := range rows {
			network := strings.TrimSpace(row.Network)
			if network == "" {
				network = "bitcoin"
			}
			addresses = append(addresses, DepositAddress{
				Asset:   "BTC",
				Network: network,
				Address: row.Address,
				Method:  network,
			})
		}
		return addresses, nil
	default:
		return nil, fmt.Errorf("%s deposit addresses are not supported yet", provider)
	}
}

// WithdrawalAddresses returns whitelisted BTC withdrawal addresses for the provider.
func (s *Service) WithdrawalAddresses(ctx context.Context, rawProvider string) ([]WithdrawalAddress, error) {
	provider, key, err := s.spotAPIKeyFor(ctx, rawProvider, PermWithdraw)
	if err != nil {
		return nil, err
	}

	switch strings.ToLower(provider) {
	case "kraken":
		client := kraken.NewClient(s.cfg.KrakenBaseURL, key.APIKey, key.APISecret)
		rows, err := client.GetWithdrawAddresses(ctx, "XBT")
		if err != nil {
			return nil, err
		}
		addresses := make([]WithdrawalAddress, 0, len(rows))
		for _, row := range rows {
			if row.Address == "" {
				continue
			}
			addresses = append(addresses, WithdrawalAddress{
				Asset:       "BTC",
				Network:     row.Method,
				Address:     row.Address,
				Tag:         row.Tag,
				Label:       row.Key,
				Whitelisted: row.Verified,
			})
		}
		return addresses, nil
	case "binance":
		client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
		rows, err := client.WithdrawAddressList(ctx)
		if err != nil {
			return nil, err
		}
		addresses := make([]WithdrawalAddress, 0, len(rows))
		for _, row := range rows {
			if row.Address == "" || !isBitcoinAsset(row.Coin) {
				continue
			}
			addresses = append(addresses, WithdrawalAddress{
				Asset:       "BTC",
				Network:     row.Network,
				Address:     row.Address,
				Tag:         row.AddressTag,
				Label:       row.Name,
				Whitelisted: row.WhiteStatus,
			})
		}
		return addresses, nil
	case "coinbase":
		address, err := s.coinbasePrimaryWalletAddress()
		if err != nil {
			return nil, err
		}
		return []WithdrawalAddress{{
			Asset: "BTC", Network: "bitcoin", Address: address,
			Label: "managed LND wallet", Whitelisted: true,
		}}, nil
	default:
		return nil, fmt.Errorf("%s withdrawal addresses are not supported yet", provider)
	}
}

// Balances returns BTC and fiat balances for the provider.
func (s *Service) Balances(ctx context.Context, rawProvider string) (*BalancesResponse, error) {
	provider, key, err := s.spotAPIKeyFor(ctx, rawProvider, PermReadBalances)
	if err != nil {
		return nil, err
	}

	switch strings.ToLower(provider) {
	case "kraken":
		client := kraken.NewClient(s.cfg.KrakenBaseURL, key.APIKey, key.APISecret)
		balances, err := client.Balance(ctx)
		if err != nil {
			return nil, err
		}
		return balancesFromKraken(balances), nil
	case "binance":
		client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
		balances, err := client.SpotBalances(ctx)
		if err != nil {
			return nil, err
		}
		return balancesFromBinance(balances), nil
	case "coinbase":
		client := coinbase.NewClient(s.cfg.CoinbaseBaseURL, key.APIKey, key.APISecret)
		accounts, err := client.ListAccounts(ctx)
		if err != nil {
			return nil, err
		}
		return balancesFromCoinbase(accounts), nil
	default:
		return nil, fmt.Errorf("balances not supported for provider %q", provider)
	}
}

// HedgePositions returns active and past hedge positions from MM transactions.
func (s *Service) HedgePositions(ctx context.Context, rawProvider string) (*HedgePositionsResponse, error) {
	provider, err := CanonicalProvider(rawProvider)
	if err != nil {
		return nil, err
	}
	transactions, err := s.repo.GetTransactionsByCEX(strings.ToLower(provider))
	if err != nil {
		return nil, err
	}

	resp := &HedgePositionsResponse{
		Active: []HedgePosition{},
		Past:   []HedgePosition{},
	}
	for _, tx := range transactions {
		if !hasJSONData(tx.CexCounterPositionOpenDetails) {
			continue
		}
		position := hedgePositionFromTransaction(tx)
		if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil && meta.RefundHedge != nil && !tx.TransactionComplete &&
			(!meta.RefundHedge.Done || meta.RefundHedge.OpenBTC > 0) {
			r := meta.RefundHedge
			replacement := position
			replacement.SizeBTC, replacement.Fee = r.SizeBTC, 0
			if r.Done {
				replacement.SizeBTC = r.OpenBTC
			}
			replacement.OpenedAt = r.StartedAt.UTC().Format(time.RFC3339)
			replacement.OpenDetails, _ = json.Marshal(r)
			replacement.ClosedAt, replacement.CloseDetails = "", nil
			resp.Active = append(resp.Active, replacement)
		}
		if hasJSONData(tx.CexCounterPositionCloseDetails) || tx.TransactionComplete {
			resp.Past = append(resp.Past, position)
			continue
		}
		resp.Active = append(resp.Active, position)
	}
	return resp, nil
}

// SpotTrades returns recent spot market fills for the provider.
func (s *Service) SpotTrades(_ context.Context, _ string, _ int) ([]SpotTrade, error) {
	return nil, errors.New("spot trades listing is not supported (hummingbot removed)")
}

// defaultMaxMarketBuyBTC is the fallback per-order cap when MAX_MARKET_BUY_BTC is unset.
const defaultMaxMarketBuyBTC = 0.001

// maxMarketBuyBTC returns the configured per-order BTC cap for market buys.
func maxMarketBuyBTC() float64 {
	raw := strings.TrimSpace(os.Getenv("MAX_MARKET_BUY_BTC"))
	if raw == "" {
		return defaultMaxMarketBuyBTC
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(value > 0) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

func marketBuyLimit() float64 {
	cap := maxMarketBuyBTC()
	if raw := strings.TrimSpace(os.Getenv("MAX_TRADE_BTC")); raw != "" {
		trade, err := strconv.ParseFloat(raw, 64)
		if err != nil || !(trade > 0) || math.IsInf(trade, 0) {
			return 0
		}
		return math.Min(cap, trade)
	}
	return cap
}

// CheckSpotSize checks the gross buy before a DEX or wallet commitment.
func (s *Service) CheckSpotSize(amount float64) error {
	if !(amount > 0 && amount <= marketBuyLimit()) {
		return fmt.Errorf("spot purchase %.8f BTC outside configured BTC limits (maximum %.8f BTC)", amount, marketBuyLimit())
	}
	return nil
}

const defaultSpotMaxSlippagePct = 1.5

// SpotMaxSlippagePct is how far above the quoted price a spot buy may go.
func SpotMaxSlippagePct(provider string) float64 { return spotMaxSlippagePct(provider) }

func spotMaxSlippagePct(provider string) float64 {
	var keys []string
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "binance":
		keys = []string{"BINANCE_SPOT_MAX_SLIPPAGE_PCT", "SPOT_MAX_SLIPPAGE_PCT"}
	case "kraken":
		keys = []string{"KRAKEN_SPOT_MAX_SLIPPAGE_PCT", "SPOT_MAX_SLIPPAGE_PCT"}
	case "coinbase":
		keys = []string{"COINBASE_SPOT_MAX_SLIPPAGE_PCT", "SPOT_MAX_SLIPPAGE_PCT"}
	default:
		keys = []string{"SPOT_MAX_SLIPPAGE_PCT"}
	}
	for _, key := range keys {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || !(v > 0) || math.IsNaN(v) || math.IsInf(v, 0) {
			return defaultSpotMaxSlippagePct
		}
		return v
	}
	return defaultSpotMaxSlippagePct
}

// CheckBinanceWithdrawal checks the planned buy before committing wallet
// funds, including the case where Binance charges its commission in BTC.
func (s *Service) CheckBinanceWithdrawal(ctx context.Context, amountBTC, maxCommissionBTC, maxNetworkFeeBTC float64) error {
	commission, err := withdrawalSats(maxCommissionBTC)
	if err != nil {
		return fmt.Errorf("invalid Binance commission reserve: %w", err)
	}
	fee, err := withdrawalSats(maxNetworkFeeBTC)
	if err != nil {
		return fmt.Errorf("invalid Binance withdrawal fee reserve: %w", err)
	}
	return s.checkBinanceWithdrawal(ctx, amountBTC, &binance.WithdrawalBudget{MaxCommissionSat: commission, MaxNetworkFeeSat: fee})
}

// Check using the withdrawal credentials, which may differ from the spot key.
func (s *Service) checkBinanceWithdrawal(ctx context.Context, amountBTC float64, budget *binance.WithdrawalBudget) error {
	_, key, err := s.spotAPIKeyFor(ctx, "Binance", PermWithdraw)
	if err != nil {
		return err
	}
	client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
	sats, err := withdrawalSats(amountBTC)
	if err != nil {
		return err
	}
	return client.CheckBTCWithdrawal(ctx, sats, budget)
}

// NormalizeSpotSize rounds a spot BTC buy quantity UP to the venue's lot step
// increment across all supported spot CEXs (Binance, Kraken, Coinbase) so the
// order size passed to CheckSpotSize and MarketBuyBTC matches what the venue fills.
func (s *Service) NormalizeSpotSize(ctx context.Context, rawProvider, fiatCurrency string, btcAmount float64) (float64, error) {
	provider, err := CanonicalProvider(rawProvider)
	if err != nil {
		return 0, err
	}
	pair := marketBuyPair(provider, fiatCurrency)
	switch strings.ToLower(provider) {
	case "binance":
		_, key, err := s.spotAPIKeyFor(ctx, provider, PermSpotTrading)
		if err != nil {
			return 0, err
		}
		client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
		filter, err := client.GetSymbolFilter(ctx, pair)
		if err != nil {
			return 0, err
		}
		return binance.NormalizeOrderQty(btcAmount, filter)
	case "kraken":
		client := kraken.NewClient(s.cfg.KrakenBaseURL, "", "")
		filter, err := client.GetAssetPair(ctx, pair)
		if err != nil {
			return 0, err
		}
		return kraken.NormalizeOrderQty(btcAmount, filter)
	case "coinbase":
		_, key, err := s.spotAPIKeyFor(ctx, provider, PermSpotTrading)
		if err != nil {
			return 0, err
		}
		client := coinbase.NewClient(s.cfg.CoinbaseBaseURL, key.APIKey, key.APISecret)
		filter, err := client.GetProduct(ctx, pair)
		if err != nil {
			return 0, err
		}
		return coinbase.NormalizeOrderQty(btcAmount, filter)
	default:
		return btcAmount, nil
	}
}

// QuerySpotOrder queries a previously submitted spot order by exchange order id
// or client order id so recovery can confirm ambiguous timeouts without
// double-buying. Supported for Binance, Kraken, and Coinbase.
func (s *Service) QuerySpotOrder(ctx context.Context, rawProvider, fiatCurrency, orderID, clientOrderID string) (*SpotOrderResult, error) {
	provider, key, err := s.spotAPIKeyFor(ctx, rawProvider, PermSpotTrading)
	if err != nil {
		return nil, err
	}
	pair := marketBuyPair(provider, fiatCurrency)
	quoteAsset := normalizeFiat(fiatCurrency)
	orderID = strings.TrimSpace(orderID)
	clientOrderID = strings.TrimSpace(clientOrderID)
	if orderID == "" && clientOrderID == "" {
		return nil, fmt.Errorf("spot order id or client order id is required")
	}

	switch strings.ToLower(provider) {
	case "binance":
		client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
		order, err := client.QueryOrder(ctx, pair, orderID, clientOrderID)
		if err != nil {
			return nil, err
		}
		requested, parseErr := strconv.ParseFloat(order.OrigQty, 64)
		if parseErr != nil || !(requested > 0) || math.IsInf(requested, 0) {
			return nil, fmt.Errorf("binance: invalid original spot quantity")
		}
		exec, execErr := executionFromBinance(*order)
		if execErr != nil {
			exec = ExecutionDetail{OrderStatus: "unknown", PollIncomplete: true}
		}
		raw, _ := json.Marshal(order)
		return &SpotOrderResult{
			Provider:      provider,
			Pair:          order.Symbol,
			Side:          order.Side,
			RequestedBTC:  requested,
			OrderID:       strconv.FormatInt(order.OrderID, 10),
			ClientOrderID: order.ClientOrderID,
			Status:        strings.ToLower(order.Status),
			Execution:     &exec,
			Raw:           raw,
		}, nil
	case "kraken":
		client := kraken.NewClient(s.cfg.KrakenBaseURL, key.APIKey, key.APISecret)
		var (
			txID string
			info kraken.OrderInfo
		)
		if orderID != "" {
			orders, err := client.QueryOrders(ctx, orderID)
			if err != nil {
				return nil, err
			}
			got, ok := orders[orderID]
			if !ok {
				return nil, fmt.Errorf("kraken: spot order %q: %w", orderID, kraken.ErrSpotOrderNotFound)
			}
			txID, info = orderID, got
		} else {
			gotID, got, err := client.QueryOrderByClientID(ctx, clientOrderID)
			if err != nil {
				return nil, err
			}
			txID, info = gotID, got
		}
		exec, execErr := executionFromKraken(info, quoteAsset)
		if execErr != nil {
			exec = ExecutionDetail{OrderStatus: "unknown", PollIncomplete: true}
		}
		reqBTC := exec.FilledBTC
		if parsedVol, pErr := parseKrakenFloat(info.Vol); pErr == nil && parsedVol > 0 {
			reqBTC = parsedVol
		}
		raw, _ := json.Marshal(info)
		cid := strings.TrimSpace(info.ClOrdID)
		if cid == "" {
			cid = clientOrderID
		}
		return &SpotOrderResult{
			Provider:      provider,
			Pair:          pair,
			Side:          "BUY",
			RequestedBTC:  reqBTC,
			OrderID:       txID,
			ClientOrderID: cid,
			Status:        exec.OrderStatus,
			Execution:     &exec,
			Raw:           raw,
		}, nil
	case "coinbase":
		client := coinbase.NewClient(s.cfg.CoinbaseBaseURL, key.APIKey, key.APISecret)
		var (
			order *coinbase.Order
			qerr  error
		)
		if orderID != "" {
			order, qerr = client.GetOrder(ctx, orderID)
		} else {
			order, qerr = client.QueryOrderByClientID(ctx, pair, clientOrderID)
		}
		if qerr != nil {
			return nil, qerr
		}
		exec, execErr := executionFromCoinbase(*order, quoteAsset)
		if execErr != nil {
			exec = ExecutionDetail{OrderStatus: "unknown", PollIncomplete: true}
		}
		raw, _ := json.Marshal(order)
		cid := strings.TrimSpace(order.ClientOrderID)
		if cid == "" {
			cid = clientOrderID
		}
		return &SpotOrderResult{
			Provider:      provider,
			Pair:          pair,
			Side:          "BUY",
			RequestedBTC:  exec.FilledBTC,
			OrderID:       order.OrderID,
			ClientOrderID: cid,
			Status:        exec.OrderStatus,
			Execution:     &exec,
			Raw:           raw,
		}, nil
	default:
		return nil, fmt.Errorf("spot order query is not supported for %s", provider)
	}
}

// normalizeFiat upper-cases fiatCurrency and defaults it to "EUR" when blank.
func normalizeFiat(fiatCurrency string) string {
	fiat := strings.ToUpper(strings.TrimSpace(fiatCurrency))
	if fiat == "" {
		fiat = "EUR"
	}
	return fiat
}

// marketBuyPair builds the exchange-native trading pair for buying BTC with fiatCurrency.
func marketBuyPair(provider, fiatCurrency string) string {
	fiat := normalizeFiat(fiatCurrency)
	switch strings.ToLower(provider) {
	case "kraken":
		return "XBT" + fiat
	case "coinbase":
		return "BTC-" + fiat
	default: // binance and others
		return "BTC" + fiat
	}
}

// PreTradeCheck runs all bid-side pre-trade checks to completion (without placing any
// order) and returns the per-check report so the UI can show exactly which checks pass
// or fail before the operator confirms the trade. It performs only read-only lookups.
func (s *Service) PreTradeCheck(ctx context.Context, p PreTradeParams) (*Report, error) {
	if s.preTradeChecker == nil {
		return nil, fmt.Errorf("bid pre-trade checker not configured")
	}
	if p.RequiredCapital <= 0 {
		return nil, fmt.Errorf("required_capital must be greater than zero")
	}
	if strings.EqualFold(strings.TrimSpace(p.Provider), "coinbase") && !strings.EqualFold(strings.TrimSpace(p.MarketSide), "ask") {
		if _, _, err := s.coinbaseBeneficiary(ctx); err != nil {
			return nil, fmt.Errorf("coinbase bid execution beneficiary is not ready: %w", err)
		}
	}
	report := s.preTradeChecker.Run(ctx, p)
	return &report, nil
}

// MarketBuyBTC places a price-bounded IOC buy for the approved BTC lot.
//
// Pre-trade validation is performed by TradeFlow before calling this execution
// primitive. Keeping orchestration there makes this service responsible only
// for placing the CEX order.
func (s *Service) MarketBuyBTC(ctx context.Context, btcAmount float64, p PreTradeParams) (*SpotOrderResult, error) {
	return s.marketBuyBTC(ctx, btcAmount, p, false)
}

// MarketBuyBTCForRefill buys replacement BTC after the hedgeless LND spend.
// The complete pre-trade gate was run immediately before that irreversible DEX
// action; rerunning it here would fail its liquidity-pool check by design.
func (s *Service) MarketBuyBTCForRefill(ctx context.Context, btcAmount float64, p PreTradeParams) (*SpotOrderResult, error) {
	return s.marketBuyBTC(ctx, btcAmount, p, false)
}

// PreviewSpotBuy applies the same live lot, withdrawal, ask and limit checks
// as submission, without posting an order. Submission repeats all checks.
func (s *Service) PreviewSpotBuy(ctx context.Context, amount float64, p PreTradeParams) error {
	_, err := s.marketBuyBTC(ctx, amount, p, true)
	return err
}

func spotLimitPrice(provider, pair string, qty, ask float64, p PreTradeParams, normalize func(float64) (float64, error)) (float64, error) {
	b := p.SpotBudget
	ref := p.QuotedReferencePrice
	if !(ref > 0 && ask > 0) || math.IsInf(ref, 0) || math.IsInf(ask, 0) {
		return 0, fmt.Errorf("%s spot buy requires a valid reference price and ask", provider)
	}
	slippage := spotMaxSlippagePct(provider)
	ceiling := ref * (1 + slippage/100)
	if ask > ceiling {
		return 0, fmt.Errorf("%s spot live ask %.2f on %s exceeds quoted reference price %.2f by more than %.2f%%", provider, ask, pair, ref, slippage)
	}
	if !(b.MaxPrice > 0 && b.MaxDebitFiat > 0 && qty > 0 && math.Abs(qty-b.QuantityBTC) < 1e-12) || math.IsInf(b.MaxPrice, 0) || math.IsInf(b.MaxDebitFiat, 0) {
		return 0, fmt.Errorf("%s spot order is missing a budget for the normalized %.8f BTC lot", provider, qty)
	}
	ceiling = min(ceiling, b.MaxPrice, b.MaxDebitFiat/qty)
	limit, err := normalize(ceiling)
	if err != nil {
		return 0, err
	}
	if !(limit > 0 && limit <= ceiling+1e-9 && ask <= limit) {
		return 0, fmt.Errorf("%s spot live ask %.8f on %s cannot be filled within the approved price limit %.8f", provider, ask, pair, ceiling)
	}
	return limit, nil
}

// SpotOrderMissing reports that the exchange answered a QuerySpotOrder and has no
// such order. A recent order can still appear later.
func SpotOrderMissing(err error) bool {
	return errors.Is(err, binance.ErrSpotOrderNotFound) || errors.Is(err, kraken.ErrSpotOrderNotFound) || errors.Is(err, coinbase.ErrSpotOrderNotFound)
}

type spotSubmissionGuardKey struct{}

// WithSpotSubmissionGuard applies to this first buy only. It runs after the
// last exchange lookup and before the order request can become ambiguous.
func WithSpotSubmissionGuard(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, spotSubmissionGuardKey{}, check)
}

var (
	// ErrNothingBought is positive proof that a buy spent nothing. A timeout or
	// an unclear receipt never carries it.
	ErrNothingBought = errors.New("no BTC was bought")
	// ErrSpotNotSubmitted is positive proof of rejection before any order request.
	ErrSpotNotSubmitted = fmt.Errorf("spot order not submitted, %w", ErrNothingBought)
	// ErrSpotRefused is the exchange's proof that it turned the order down.
	ErrSpotRefused = fmt.Errorf("spot order refused, %w", ErrNothingBought)
	// ErrSpotNotFilled is the exchange's proof that it closed the order empty.
	// Orders are price-limited, so this is a normal outcome in a moving market.
	ErrSpotNotFilled = fmt.Errorf("spot order closed without a fill, %w", ErrNothingBought)
)

// Unfilled returns ErrSpotNotFilled if the exchange proves that the order is
// closed and bought nothing. It returns nil for a fill and for any receipt that
// leaves the outcome open.
func (r *SpotOrderResult) Unfilled() error {
	if r == nil || strings.TrimSpace(r.OrderID) == "" || r.Execution == nil || r.Execution.PollIncomplete {
		return nil
	}
	exec := r.Execution
	if exec.FilledBTC != 0 || exec.FilledFiat != 0 || exec.AverageRate != 0 {
		return nil
	}
	for _, fee := range exec.Fees {
		if fee.Amount != 0 {
			return nil
		}
	}
	switch status := normalizeOrderStatus(exec.OrderStatus); status {
	case "canceled", "expired":
		return fmt.Errorf("%w: %s order %s is %s", ErrSpotNotFilled, r.Provider, r.OrderID, status)
	default:
		return nil
	}
}

func (s *Service) marketBuyBTC(ctx context.Context, btcAmount float64, p PreTradeParams, preview bool) (receipt *SpotOrderResult, err error) {
	// Only this layer knows whether an order call could have reached the venue.
	// Once we enter the connector even a timeout must remain ambiguous.
	submitted := false
	defer func() {
		if err != nil && !preview && !submitted {
			err = fmt.Errorf("%w: %w", ErrSpotNotSubmitted, err)
		}
	}()
	if btcAmount <= 0 {
		return nil, fmt.Errorf("btc_amount must be greater than zero")
	}
	if cap := marketBuyLimit(); !(btcAmount <= cap) {
		return nil, fmt.Errorf("btc_amount %.8f exceeds the configured per-order cap of %.8f BTC", btcAmount, cap)
	}
	if p.RequiredCapital <= 0 {
		return nil, fmt.Errorf("required_capital must be greater than zero")
	}
	if !preview {
		binding, ok := ctx.Value(spotBindingKey{}).(SpotBinding)
		if !ok || binding.SpotKey == "" || binding.WithdrawalKey == "" || strings.TrimSpace(p.SpotClientOrderID) == "" {
			return nil, fmt.Errorf("spot submission requires admitted credentials and a stable client order ID")
		}
	}
	beginSubmission := func() error {
		if check, ok := ctx.Value(spotSubmissionGuardKey{}).(func(context.Context) error); ok {
			if err := check(ctx); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		submitted = true
		return nil
	}
	provider, key, err := s.spotAPIKeyFor(ctx, p.Provider, PermSpotTrading)
	if err != nil {
		return nil, err
	}
	pair := marketBuyPair(provider, p.FiatCurrency)
	result := &SpotOrderResult{
		Provider:     provider,
		Pair:         pair,
		Side:         "BUY",
		RequestedBTC: btcAmount,
		SubmittedAt:  time.Now().UTC().Format(time.RFC3339),
	}

	quoteAsset := normalizeFiat(p.FiatCurrency)

	switch strings.ToLower(provider) {
	case "kraken":
		client := kraken.NewClient(s.cfg.KrakenBaseURL, key.APIKey, key.APISecret)
		filter, err := client.GetAssetPair(ctx, pair)
		if err != nil {
			return nil, fmt.Errorf("kraken spot pair rules (%s): %w", pair, err)
		}
		qty, err := kraken.NormalizeOrderQty(btcAmount, filter)
		if err != nil {
			return nil, err
		}
		if cap := marketBuyLimit(); !(qty <= cap) {
			return nil, fmt.Errorf("normalized btc_amount %.8f exceeds the configured per-order cap of %.8f BTC", qty, cap)
		}
		ask, err := client.TickerAsk(ctx, pair)
		if err != nil {
			return nil, fmt.Errorf("kraken spot live ask (%s): %w", pair, err)
		}
		if filter.CostMin > 0 && qty*ask+1e-6 < filter.CostMin {
			return nil, fmt.Errorf("%w: kraken spot notional %.2f %s on %s is below minimum cost %.2f %s", cex.ErrBelowMinimum, qty*ask, quoteAsset, pair, filter.CostMin, quoteAsset)
		}
		maxLimitPrice, err := spotLimitPrice(provider, pair, qty, ask, p, func(ceiling float64) (float64, error) {
			return kraken.NormalizeLimitPrice(ceiling, filter)
		})
		if err != nil {
			return nil, err
		}
		if preview {
			return nil, nil
		}
		result.RequestedBTC = qty
		result.ClientOrderID = strings.TrimSpace(p.SpotClientOrderID)
		if err := beginSubmission(); err != nil {
			return nil, err
		}
		order, err := client.BuyWithOptions(ctx, pair, qty, maxLimitPrice, filter.PairDecimals, p.SpotClientOrderID)
		if err != nil {
			return nil, err
		}
		if len(order.TxID) > 0 {
			result.OrderID = order.TxID[0]
		}
		result.Status = "submitted"
		result.Raw, _ = json.Marshal(order)
		if result.OrderID != "" {
			exec := s.krakenExecution(ctx, client, result.OrderID, quoteAsset)
			result.Execution = &exec
		}
	case "binance":
		client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
		filter, err := client.GetSymbolFilter(ctx, pair)
		if err != nil {
			return nil, fmt.Errorf("binance spot symbol filter (%s): %w", pair, err)
		}
		qty, err := binance.NormalizeOrderQty(btcAmount, filter)
		if err != nil {
			return nil, err
		}
		if cap := marketBuyLimit(); !(qty <= cap) {
			return nil, fmt.Errorf("normalized btc_amount %.8f exceeds the configured per-order cap of %.8f BTC", qty, cap)
		}
		// A refill or resumed Bisq buy can run long after the original plan.
		if err := s.CheckBinanceWithdrawal(ctx, max(qty, p.SpotBudget.WithdrawBTC), p.SpotBudget.MaxCommissionBTC, p.SpotBudget.MaxNetworkFeeBTC); err != nil {
			return nil, err
		}
		ask, err := client.BookTickerAsk(ctx, pair)
		if err != nil {
			return nil, fmt.Errorf("binance spot live ask (%s): %w", pair, err)
		}
		if filter.MinNotional > 0 && qty*ask+1e-6 < filter.MinNotional {
			return nil, fmt.Errorf("%w: binance spot notional %.2f %s on %s is below minimum notional %.2f %s", cex.ErrBelowMinimum, qty*ask, quoteAsset, pair, filter.MinNotional, quoteAsset)
		}
		if !(filter.TickSize > 0) {
			return nil, fmt.Errorf("binance spot price tick unavailable for %s", pair)
		}
		maxLimitPrice, err := spotLimitPrice(provider, pair, qty, ask, p, func(ceiling float64) (float64, error) {
			return binance.NormalizeLimitPrice(ceiling, filter)
		})
		if err != nil {
			return nil, err
		}
		if preview {
			return nil, nil
		}
		result.RequestedBTC = qty
		if err := beginSubmission(); err != nil {
			return nil, err
		}
		order, err := client.LimitIOCBuyWithClientID(ctx, pair, qty, maxLimitPrice, p.SpotClientOrderID)
		if err != nil {
			return nil, err
		}
		result.OrderID = strconv.FormatInt(order.OrderID, 10)
		result.ClientOrderID = order.ClientOrderID
		result.Pair, result.Side = order.Symbol, order.Side
		result.Status = strings.ToLower(order.Status)
		result.Raw, _ = json.Marshal(order)
		exec, execErr := executionFromBinance(*order)
		if execErr != nil {
			exec = ExecutionDetail{OrderStatus: "unknown", PollIncomplete: true}
		}
		result.Execution = &exec
	case "coinbase":
		client := coinbase.NewClient(s.cfg.CoinbaseBaseURL, key.APIKey, key.APISecret)
		filter, err := client.GetProduct(ctx, pair)
		if err != nil {
			return nil, fmt.Errorf("coinbase spot product rules (%s): %w", pair, err)
		}
		qty, err := coinbase.NormalizeOrderQty(btcAmount, filter)
		if err != nil {
			return nil, err
		}
		if cap := marketBuyLimit(); !(qty <= cap) {
			return nil, fmt.Errorf("normalized btc_amount %.8f exceeds the configured per-order cap of %.8f BTC", qty, cap)
		}
		ask, err := client.BestAsk(ctx, pair)
		if err != nil {
			if filter.Price > 0 {
				ask = filter.Price
			} else {
				return nil, fmt.Errorf("coinbase spot live ask (%s): %w", pair, err)
			}
		}
		if filter.QuoteMinSize > 0 && qty*ask+1e-6 < filter.QuoteMinSize {
			return nil, fmt.Errorf("%w: coinbase spot notional %.2f %s on %s is below minimum notional %.2f %s", cex.ErrBelowMinimum, qty*ask, quoteAsset, pair, filter.QuoteMinSize, quoteAsset)
		}
		if !(filter.QuoteIncrement > 0) {
			return nil, fmt.Errorf("coinbase spot price increment unavailable for %s", pair)
		}
		maxLimitPrice, err := spotLimitPrice(provider, pair, qty, ask, p, func(ceiling float64) (float64, error) {
			return coinbase.NormalizeLimitPrice(ceiling, filter)
		})
		if err != nil {
			return nil, err
		}
		if preview {
			return nil, nil
		}
		result.RequestedBTC = qty
		result.ClientOrderID = strings.TrimSpace(p.SpotClientOrderID)
		if err := beginSubmission(); err != nil {
			return nil, err
		}
		order, err := client.BuyWithOptions(ctx, pair, qty, maxLimitPrice, p.SpotClientOrderID)
		if err != nil {
			return nil, err
		}
		result.OrderID = order.SuccessResponse.OrderID
		result.Status = "submitted"
		result.Raw, _ = json.Marshal(order)
		if result.OrderID != "" {
			exec := s.coinbaseExecution(ctx, client, result.OrderID, quoteAsset)
			result.Execution = &exec
		}
	default:
		return nil, fmt.Errorf("market buy is not supported for %s yet", provider)
	}

	return result, nil
}

// ConfirmedLNDOnChainBTC returns the confirmed balance used as the durable
// hedgeless pool target.
func (s *Service) ConfirmedLNDOnChainBTC(ctx context.Context) (float64, error) {
	if s.lnd == nil {
		return 0, fmt.Errorf("LND wallet not available")
	}
	bal, err := s.lnd.OnChainBalance(ctx)
	if err != nil {
		return 0, err
	}
	return float64(lnd.SpendableConfirmedSat(bal)) / 1e8, nil
}

// LNDPoolBalanceBTC returns the balance whose pre-spend target must be restored.
// On-chain DEXes use confirmed wallet UTXOs. RoboSats consumes local channel
// balance, so its pool target is total spendable LND BTC across both forms.
func (s *Service) LNDPoolBalanceBTC(ctx context.Context, dex string) (float64, error) {
	onChain, err := s.ConfirmedLNDOnChainBTC(ctx)
	if err != nil || !strings.EqualFold(strings.TrimSpace(dex), "robosats") {
		return onChain, err
	}
	bal, err := s.lnd.ChannelBalance(ctx)
	if err != nil {
		return 0, err
	}
	return onChain + float64(bal.GetLocalBalance().GetSat())/1e8, nil
}

// marketBuyPollMaxAttempts and marketBuyPollDelay bound how long MarketBuyBTC waits
// for Kraken/Coinbase to report a terminal order status before giving up and
// returning best-effort (PollIncomplete) execution detail. The order itself has
// already been placed by this point, so exhausting the budget never fails the
// overall request.
const (
	marketBuyPollMaxAttempts = 10
	marketBuyPollDelay       = 500 * time.Millisecond
)

// pollUntilTerminal calls fetch repeatedly (up to maxAttempts times, sleeping delay
// between attempts and honoring ctx cancellation) until fetch reports a terminal
// result or the attempt budget is exhausted. exhausted is true when every attempt
// returned terminal=false without error; err carries the error from the final
// attempt, if any.
func pollUntilTerminal(ctx context.Context, maxAttempts uint, delay time.Duration, fetch func(ctx context.Context) (terminal bool, err error)) (exhausted bool, err error) {
	_, err = backoff.Retry(ctx, func() (struct{}, error) {
		terminal, err := fetch(ctx)
		if err == nil && !terminal {
			err = errNotTerminal
		}
		return struct{}{}, err
	},
		backoff.WithBackOff(backoff.NewConstantBackOff(delay)),
		backoff.WithMaxTries(maxAttempts),
		backoff.WithMaxElapsedTime(0),
	)
	if errors.Is(err, errNotTerminal) {
		return true, nil
	}
	return err != nil, err
}

var errNotTerminal = errors.New("order is not terminal yet")

// krakenExecution polls Kraken's QueryOrders for txID until the order reaches a
// terminal status (or the poll budget is exhausted), then translates whatever was
// last seen into the common ExecutionDetail schema.
func (s *Service) krakenExecution(ctx context.Context, client *kraken.Client, txID, quoteAsset string) ExecutionDetail {
	var last kraken.OrderInfo
	exhausted, err := pollUntilTerminal(ctx, marketBuyPollMaxAttempts, marketBuyPollDelay, func(ctx context.Context) (bool, error) {
		orders, err := client.QueryOrders(ctx, txID)
		if err != nil {
			return false, err
		}
		info, ok := orders[txID]
		if !ok {
			return false, fmt.Errorf("kraken: order %s not found in QueryOrders response", txID)
		}
		last = info
		switch strings.ToLower(strings.TrimSpace(info.Status)) {
		case "closed", "canceled", "expired":
			return true, nil
		default:
			return false, nil
		}
	})
	exec, translateErr := executionFromKraken(last, quoteAsset)
	if translateErr != nil {
		exec = ExecutionDetail{OrderStatus: "unknown"}
	}
	if exhausted || err != nil {
		exec.PollIncomplete = true
	}
	return exec
}

// coinbaseExecution polls Coinbase's GetOrder for orderID until the order reaches a
// terminal status (or the poll budget is exhausted), then translates whatever was
// last seen into the common ExecutionDetail schema.
func (s *Service) coinbaseExecution(ctx context.Context, client *coinbase.Client, orderID, quoteAsset string) ExecutionDetail {
	var last coinbase.Order
	exhausted, err := pollUntilTerminal(ctx, marketBuyPollMaxAttempts, marketBuyPollDelay, func(ctx context.Context) (bool, error) {
		order, err := client.GetOrder(ctx, orderID)
		if err != nil {
			return false, err
		}
		last = *order
		switch strings.ToUpper(strings.TrimSpace(order.Status)) {
		case "FILLED", "CANCELLED", "EXPIRED", "FAILED":
			return true, nil
		default:
			return false, nil
		}
	})
	exec, translateErr := executionFromCoinbase(last, quoteAsset)
	if translateErr != nil {
		exec = ExecutionDetail{OrderStatus: "unknown"}
	}
	if exhausted || err != nil {
		exec.PollIncomplete = true
	}
	return exec
}

// normalizeOrderStatus maps an exchange-specific order status string to one of the
// common ExecutionDetail.OrderStatus values: "filled", "partially_filled", "open",
// "canceled", "expired", or "unknown" for anything not recognized.
func normalizeOrderStatus(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CLOSED", "FILLED":
		return "filled"
	case "PARTIALLY_FILLED":
		return "partially_filled"
	case "OPEN", "PENDING", "NEW":
		return "open"
	case "CANCELED", "CANCELLED", "FAILED": // FAILED is Coinbase's final state for an order that stopped.
		return "canceled"
	case "EXPIRED", "EXPIRED_IN_MATCH": // Binance stopped the order against one of our own.
		return "expired"
	default:
		return "unknown"
	}
}

// executionFromKraken translates a Kraken QueryOrders result for a single order into
// the common ExecutionDetail schema. quoteAsset labels the fee line, since Kraken's
// fee field is always in the pair's quote currency but doesn't carry an asset code.
func executionFromKraken(order kraken.OrderInfo, quoteAsset string) (ExecutionDetail, error) {
	if strings.TrimSpace(order.VolExec) == "" {
		return ExecutionDetail{}, fmt.Errorf("kraken: missing executed volume") // Not an empty fill.
	}
	volExec, err := parseKrakenFloat(order.VolExec)
	if err != nil {
		return ExecutionDetail{}, err
	}
	cost, err := parseKrakenFloat(order.Cost)
	if err != nil {
		return ExecutionDetail{}, err
	}
	price, err := parseKrakenFloat(order.Price)
	if err != nil {
		return ExecutionDetail{}, err
	}
	fee, err := parseKrakenFloat(order.Fee)
	if err != nil {
		return ExecutionDetail{}, err
	}

	status := normalizeOrderStatus(order.Status)
	if status == "filled" && volExec == 0 {
		// "closed" with nothing executed (e.g. rejected-then-closed) isn't a real fill.
		status = "unknown"
	}

	exec := ExecutionDetail{
		FilledBTC:   volExec,
		AverageRate: price,
		FilledFiat:  cost,
		OrderStatus: status,
	}
	if fee > 0 {
		feeAsset := quoteAsset
		for _, flag := range strings.Split(strings.ToLower(order.OFlags), ",") {
			if strings.TrimSpace(flag) == "fcib" {
				feeAsset = "BTC"
				break
			}
		}
		exec.Fees = []FeeLine{{Asset: feeAsset, Amount: fee}}
	}
	return exec, nil
}

// parseKrakenFloat parses one of Kraken's decimal-string numeric fields, treating an
// empty string as zero (e.g. for an order that hasn't accrued cost/fee yet).
func parseKrakenFloat(raw string) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	return strconv.ParseFloat(raw, 64)
}

// executionFromBinance translates a Binance OrderResponse (with its Fills slice) into
// the common ExecutionDetail schema. Rate/filled amounts and fees are derived from the
// same Fills array so they stay internally consistent; if Fills is empty (only possible
// if Binance ever changes its default response type for market orders), it falls back
// to the top-level ExecutedQty/CummulativeQuoteQty fields with no fee data.
func executionFromBinance(order binance.OrderResponse) (ExecutionDetail, error) {
	status := normalizeOrderStatus(order.Status)

	if len(order.Fills) == 0 {
		filledBTC, err := strconv.ParseFloat(strings.TrimSpace(order.ExecutedQty), 64)
		if err != nil {
			return ExecutionDetail{}, err
		}
		filledFiat, err := strconv.ParseFloat(strings.TrimSpace(order.CummulativeQuoteQty), 64)
		if err != nil {
			return ExecutionDetail{}, err
		}
		var avgRate float64
		if filledBTC > 0 {
			avgRate = filledFiat / filledBTC
		}
		return ExecutionDetail{
			FilledBTC:   filledBTC,
			AverageRate: avgRate,
			FilledFiat:  filledFiat,
			OrderStatus: status,
			// A FILLED summary without trades cannot prove commission.
			// Retain totals for review, but never withdraw against it.
			PollIncomplete: status == "filled",
		}, nil
	}

	var filledBTC, filledFiat float64
	feesByAsset := map[string]float64{}
	for _, fill := range order.Fills {
		price, err := strconv.ParseFloat(strings.TrimSpace(fill.Price), 64)
		if err != nil {
			return ExecutionDetail{}, err
		}
		qty, err := strconv.ParseFloat(strings.TrimSpace(fill.Qty), 64)
		if err != nil {
			return ExecutionDetail{}, err
		}
		commission, err := strconv.ParseFloat(strings.TrimSpace(fill.Commission), 64)
		if err != nil {
			return ExecutionDetail{}, err
		}
		filledBTC += qty
		filledFiat += price * qty
		if commission != 0 {
			asset := strings.ToUpper(strings.TrimSpace(fill.CommissionAsset))
			feesByAsset[asset] += commission
		}
	}

	var avgRate float64
	if filledBTC > 0 {
		avgRate = filledFiat / filledBTC
	}
	return ExecutionDetail{
		FilledBTC:   filledBTC,
		AverageRate: avgRate,
		FilledFiat:  filledFiat,
		Fees:        feeLinesFromMap(feesByAsset),
		OrderStatus: status,
	}, nil
}

// executionFromCoinbase translates a Coinbase GetOrder result into the common
// ExecutionDetail schema. quoteAsset labels the fee line, since Coinbase's total_fees
// is unlabeled (always the quote currency for a market_market_ioc spot buy). FilledFiat
// is recomputed from rate*size rather than read from the version-dependent filled_value
// field.
func executionFromCoinbase(order coinbase.Order, quoteAsset string) (ExecutionDetail, error) {
	if strings.TrimSpace(order.FilledSize) == "" {
		return ExecutionDetail{}, fmt.Errorf("coinbase: missing filled size") // Not an empty fill.
	}
	avgRate, err := parseCoinbaseFloat(order.AverageFilledPrice)
	if err != nil {
		return ExecutionDetail{}, err
	}
	filledBTC, err := parseCoinbaseFloat(order.FilledSize)
	if err != nil {
		return ExecutionDetail{}, err
	}
	fee, err := parseCoinbaseFloat(order.TotalFees)
	if err != nil {
		return ExecutionDetail{}, err
	}

	status := normalizeOrderStatus(order.Status)
	if status == "filled" && filledBTC == 0 {
		status = "unknown"
	}
	exec := ExecutionDetail{
		FilledBTC:   filledBTC,
		AverageRate: avgRate,
		FilledFiat:  avgRate * filledBTC,
		OrderStatus: status,
	}
	if fee > 0 {
		exec.Fees = []FeeLine{{Asset: quoteAsset, Amount: fee}}
	}
	return exec, nil
}

// parseCoinbaseFloat parses one of Coinbase's decimal-string numeric fields, treating
// an empty string as zero.
func parseCoinbaseFloat(raw string) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	return strconv.ParseFloat(raw, 64)
}

// feeLinesFromMap turns an asset->amount fee total map into a sorted []FeeLine, for
// deterministic output (test and UI rendering both benefit from stable ordering).
func feeLinesFromMap(feesByAsset map[string]float64) []FeeLine {
	if len(feesByAsset) == 0 {
		return nil
	}
	assets := make([]string, 0, len(feesByAsset))
	for asset := range feesByAsset {
		assets = append(assets, asset)
	}
	sort.Strings(assets)
	lines := make([]FeeLine, 0, len(assets))
	for _, asset := range assets {
		lines = append(lines, FeeLine{Asset: asset, Amount: feesByAsset[asset]})
	}
	return lines
}

const defaultMaxHedgeBTC = 0.001

func maxHedgeBTC() float64 {
	raw := strings.TrimSpace(os.Getenv("MAX_HEDGE_BTC"))
	if raw == "" {
		return defaultMaxHedgeBTC
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(value > 0) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

// A missing order may still be propagating and never authorizes a retry.
var ErrHedgeOrderNotFound = cex.ErrFuturesOrderNotFound

// ErrHedgeAccountIdentityMismatch is returned when the active API keys for a
// futures venue cannot be proven to belong to the trade's pinned exchange
// account. Settlement and recovery must park rather than inspect or close on a
// different account.
var ErrHedgeAccountIdentityMismatch = errors.New("hedge exchange account identity mismatch")

// HedgeOpenResult is the normalized result of opening a perpetual hedge position.
type HedgeOpenResult struct {
	Venue       string  `json:"venue"`
	Instrument  string  `json:"instrument"`
	Side        string  `json:"side"`
	BTCNotional float64 `json:"btc_notional"`
	OrderID     string  `json:"order_id"`
	// ClientOrderID is the per-trade idempotency key sent at placement. It is
	// persisted with the trade so an ambiguous placement can be reconciled by
	// id (QueryHedgeOrder) instead of by aggregate position size.
	ClientOrderID string                   `json:"client_order_id,omitempty"`
	Account       *db.HedgeAccountIdentity `json:"account,omitempty"`
	Status        string                   `json:"status"`
	SubmittedAt   string                   `json:"submitted_at"`
	Raw           json.RawMessage          `json:"raw,omitempty"`
}

// HedgeOrderStatus is the normalized, order-level state of one hedge order: the
// venue's record for a single placement, used to reconcile ambiguous outcomes
// and to attribute fills to the trade that placed them.
type HedgeOrderStatus struct {
	Venue         string `json:"venue"`
	Instrument    string `json:"instrument"`
	OrderID       string `json:"order_id"`
	ClientOrderID string `json:"client_order_id,omitempty"`
	Side          string `json:"side,omitempty"`
	// Status is normalized: "filled", "open", "partially_filled", "cancelled",
	// "rejected" or "expired".
	Status string `json:"status"`
	// FilledBTC is this order's cumulative filled size in BTC — and only this
	// order's. It is the attribution proof; aggregate position size is not.
	FilledBTC float64 `json:"filled_btc"`
}

var supportedHedgeVenues = map[string]bool{
	"kraken_futures":   true,
	"coinbase_futures": true,
	"binance_futures":  true,
}

// CheckHedgeSize checks a proposed quote without modifying the futures account.
// For a 1:1 hedge, the spot lot and trade exposure must also fit after reserves.
func (s *Service) CheckHedgeSize(ctx context.Context, venue, instrument string, size, available, spotOverhead float64) error {
	capBTC := math.Min(maxHedgeBTC(), available)
	if spotOverhead >= 0 {
		capBTC = math.Min(capBTC, marketBuyLimit()-spotOverhead)
	}
	if strings.EqualFold(venue, "binance_futures") {
		if instrument == "" {
			instrument = s.ActiveHedgeInstrument(ctx, venue)
		}
		client := binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, "", "")
		return client.CheckSizeWithin(ctx, instrument, size, capBTC)
	}
	if !(size > 0 && size <= capBTC) {
		return fmt.Errorf("hedge %.8f BTC exceeds remaining allowance %.8f BTC", size, capBTC)
	}
	return s.CheckHedgeInstrumentFor(ctx, venue, instrument, size)
}

// HedgeSizeWithin returns the largest hedge the venue accepts without exceeding
// maxBTC, or zero when maxBTC is below the venue minimum. It never rounds up.
func (s *Service) HedgeSizeWithin(ctx context.Context, venue, instrument string, maxBTC float64) (float64, error) {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if !supportedHedgeVenues[venue] {
		return 0, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	if !(maxBTC > 0) || math.IsInf(maxBTC, 0) {
		return 0, fmt.Errorf("hedge size must be positive")
	}
	maxBTC = math.Min(maxBTC, maxHedgeBTC())
	if venue == "binance_futures" {
		instrument = strings.ToUpper(strings.TrimSpace(instrument))
		if instrument == "" {
			instrument = s.ActiveHedgeInstrument(ctx, venue)
		}
		return binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, "", "").LargestSizeWithin(ctx, instrument, maxBTC)
	}
	// Kraken and Coinbase linear perpetuals trade in 0.0001 BTC lots. The
	// venue rejects the order if that ever changes.
	return cex.RoundDownToStep(maxBTC, 0.0001), nil
}

// CheckHedgeInstrument rejects an unusable hedge before committing spot capital.
func (s *Service) CheckHedgeInstrument(ctx context.Context, venue string, size float64) error {
	return s.CheckHedgeInstrumentFor(ctx, venue, "", size)
}

// CheckHedgeInstrumentFor validates a specific pinned futures instrument (or the
// venue's active instrument when blank) and verifies the account is flat.
func (s *Service) CheckHedgeInstrumentFor(ctx context.Context, venue, instrument string, size float64) error {
	return s.CheckHedgeInstrumentForAccount(ctx, venue, instrument, size, nil)
}

// CheckHedgeInstrumentForAccount validates a specific pinned futures instrument
// and verifies the pinned exchange account is flat before buying spot.
func (s *Service) CheckHedgeInstrumentForAccount(ctx context.Context, venue, instrument string, size float64, account *db.HedgeAccountIdentity) error {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if !supportedHedgeVenues[venue] {
		return fmt.Errorf("unsupported hedge venue %q", venue)
	}
	if !(size > 0 && size <= maxHedgeBTC()) {
		return fmt.Errorf("hedge size outside configured cap")
	}
	resolvedInstrument := strings.ToUpper(strings.TrimSpace(instrument))
	if resolvedInstrument == "" {
		resolvedInstrument = s.ActiveHedgeInstrument(ctx, venue)
	}
	switch venue {
	case "kraken_futures":
		if err := kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, "", "").WithInstrument(resolvedInstrument).CheckInstrument(ctx, size); err != nil {
			return err
		}
	case "binance_futures":
		key, _, err := s.resolveFuturesKeyForAccount(ctx, venue, account, false, false)
		if err != nil {
			return err
		}
		if err := binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(resolvedInstrument).CheckInstrument(ctx, resolvedInstrument, size); err != nil {
			return err
		}
	case "coinbase_futures":
		key, _, err := s.resolveFuturesKeyForAccount(ctx, venue, account, false, false)
		if err != nil {
			return err
		}
		if err := coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase).CheckInstrument(ctx, resolvedInstrument, size); err != nil {
			return err
		}
	}
	live, err := s.liveHedgePosition(ctx, venue, resolvedInstrument, account, false)
	if err != nil {
		return err
	}
	if live == nil || live.Side != "flat" || live.SizeBTC != 0 {
		return fmt.Errorf("expected a flat hedge account before buying spot")
	}
	return nil
}

// PrepareHedge configures the pinned Binance futures account immediately
// before submitting spot. Previews and recovery lookups must stay read-only.
func (s *Service) PrepareHedge(ctx context.Context, p pretrade.Params) error {
	if !strings.EqualFold(strings.TrimSpace(p.HedgeVenue), "binance_futures") {
		return nil
	}
	sym := strings.ToUpper(strings.TrimSpace(p.HedgeInstrument))
	if sym == "" || !p.HedgeAccount.IsPinned() {
		return fmt.Errorf("Binance hedge requires a pinned instrument and account")
	}
	key, _, err := s.resolveFuturesKeyForAccount(ctx, "binance_futures", p.HedgeAccount, true, true)
	if err != nil {
		return err
	}
	client := binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(sym)
	return client.PrepareHedge(ctx, p.HedgeNotionalBTC, int(clampHedgeLeverage(p.HedgeLeverage)))
}

// futuresMarginCushion multiplies initial margin by 1.15 to ensure maintenance
// margin and funding headroom before opening a hedge on any futures venue.
const futuresMarginCushion = 1.15

// CheckHedgeMargin verifies the futures wallet has enough available margin for
// the active hedge instrument before spot capital is spent in hedgefull mode.
func (s *Service) CheckHedgeMargin(ctx context.Context, venue string, notionalBTC, leverage, refPrice float64) error {
	return s.CheckHedgeMarginFor(ctx, venue, "", notionalBTC, leverage, refPrice)
}

// CheckHedgeMarginFor verifies available futures margin for a pinned instrument
// (or the active instrument when blank) across all supported futures venues.
func (s *Service) CheckHedgeMarginFor(ctx context.Context, venue, instrument string, notionalBTC, leverage, refPrice float64) error {
	return s.CheckHedgeMarginForAccount(ctx, venue, instrument, notionalBTC, leverage, refPrice, nil)
}

// CheckHedgeMarginForAccount verifies available futures margin on the exact
// pinned exchange account (when supplied) before spot capital is spent.
func (s *Service) CheckHedgeMarginForAccount(ctx context.Context, venue, instrument string, notionalBTC, leverage, _ float64, account *db.HedgeAccountIdentity) error {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if notionalBTC <= 0 {
		return nil
	}
	if !supportedHedgeVenues[venue] {
		return fmt.Errorf("unsupported hedge venue %q for margin check", venue)
	}
	key, _, err := s.resolveFuturesKeyForAccount(ctx, venue, account, false, false)
	if err != nil {
		return err
	}
	resolvedInstrument := strings.ToUpper(strings.TrimSpace(instrument))
	if resolvedInstrument == "" {
		resolvedInstrument = s.ActiveHedgeInstrument(ctx, venue)
	}
	switch venue {
	case "binance_futures":
		quoteAsset := "USDT"
		if strings.HasSuffix(resolvedInstrument, "USDC") {
			quoteAsset = "USDC"
		}
		client := binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(resolvedInstrument)
		markPrice, err := client.MarkPrice(ctx, resolvedInstrument)
		if err != nil {
			return err
		}
		available, err := client.AvailableMargin(ctx, quoteAsset)
		if err != nil {
			return err
		}
		// Clamp leverage to the global supported cap (5x) so isolated margin
		// never opens with a liquidation move inside the modeled stress move.
		// Also match OpenHedge's integer leverage truncation (Binance Futures
		// accepts integer leverage only).
		levInt := int(clampHedgeLeverage(leverage))
		lev := float64(levInt)
		required := requiredHedgeMargin(venue, notionalBTC, markPrice, lev)
		if available < required {
			return fmt.Errorf("insufficient Binance Futures %s margin for %s: available %.2f %s, required %.2f %s (%.8f BTC @ %.2f / %.0fx + 15%% cushion)",
				quoteAsset, resolvedInstrument, available, quoteAsset, required, quoteAsset, notionalBTC, markPrice, lev)
		}
		return nil

	case "kraken_futures":
		client := kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, key.APIKey, key.APISecret).WithInstrument(resolvedInstrument)
		// Kraken's multi-collateral flexible-futures wallet reports availableMargin
		// in USD, so price notional BTC against PF_XBTUSD (USD mark price).
		usdMarkPrice, err := client.MarkPrice(ctx, "PF_XBTUSD")
		if err != nil {
			return err
		}
		availableUSD, err := client.AvailableMarginUSD(ctx)
		if err != nil {
			return err
		}
		lev := clampHedgeLeverage(leverage)
		requiredUSD := requiredHedgeMargin(venue, notionalBTC, usdMarkPrice, lev)
		if availableUSD < requiredUSD {
			return fmt.Errorf("insufficient Kraken Futures USD margin for %s: available %.2f USD, required %.2f USD (%.8f BTC @ %.2f USD / %.2fx + 15%% cushion)",
				resolvedInstrument, availableUSD, requiredUSD, notionalBTC, usdMarkPrice, lev)
		}
		return nil

	case "coinbase_futures":
		client := coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase)
		markPrice, err := client.MarkPrice(ctx, resolvedInstrument)
		if err != nil {
			return err
		}
		availableUSD, err := client.AvailableMarginUSD(ctx)
		if err != nil {
			return err
		}
		lev := clampHedgeLeverage(leverage)
		requiredUSD := requiredHedgeMargin(venue, notionalBTC, markPrice, lev)
		if availableUSD < requiredUSD {
			return fmt.Errorf("insufficient Coinbase Futures USD margin for %s: available %.2f USD, required %.2f USD (%.8f BTC @ %.2f USD / %.2fx + 15%% cushion)",
				resolvedInstrument, availableUSD, requiredUSD, notionalBTC, markPrice, lev)
		}
		return nil
	default:
		return fmt.Errorf("unsupported hedge venue %q for margin check", venue)
	}
}

func clampHedgeLeverage(leverage float64) float64 {
	if leverage < 1 || math.IsNaN(leverage) || math.IsInf(leverage, 0) {
		return 1
	}
	maxLev := hedge.MaxSupportedLeverage()
	if maxLev > 0 && leverage > maxLev {
		return maxLev
	}
	return leverage
}

// requiredHedgeMargin computes the minimum available margin needed before
// opening a futures hedge: the greater of initial margin (notional / leverage)
// and stress-move + maintenance margin, multiplied by futuresMarginCushion.
func requiredHedgeMargin(venue string, notionalBTC, markPrice, leverage float64) float64 {
	notional := notionalBTC * markPrice
	im := notional / leverage
	mm := 0.01
	if profile, err := hedge.DefaultVenueProfile(hedge.Venue(venue)); err == nil && profile.MaintenanceMarginRate > 0 {
		mm = profile.MaintenanceMarginRate
	}
	stressFloor := notional * (hedge.DefaultStressMovePct() + mm)
	return math.Max(im, stressFloor) * futuresMarginCushion
}

// OpenHedge opens a perpetual hedge position on the given futures venue using
// the venue's active hedge instrument.
func (s *Service) OpenHedge(ctx context.Context, venue, side string, btcNotional, leverage float64, clientOrderID string) (*HedgeOpenResult, error) {
	return s.OpenHedgeInstrument(ctx, venue, "", side, btcNotional, leverage, clientOrderID)
}

// OpenHedgeInstrument opens a perpetual hedge position on the specified pinned
// instrument (or the venue's active instrument when instrument is blank).
func (s *Service) OpenHedgeInstrument(ctx context.Context, venue, instrument, side string, btcNotional, leverage float64, clientOrderID string) (*HedgeOpenResult, error) {
	return s.OpenHedgeForAccount(ctx, venue, instrument, side, btcNotional, leverage, clientOrderID, nil)
}

// OpenHedgeForAccount opens a perpetual hedge position on the exact pinned
// instrument and exchange account (or resolves and pins the preferred futures
// account when account is nil). The returned HedgeOpenResult always records
// the pinned account identity used to place the order.
//
// An error leaves the result unknown unless it carries cex.ErrNotSent or
// cex.ErrRefused.
func (s *Service) OpenHedgeForAccount(ctx context.Context, venue, instrument, side string, btcNotional, leverage float64, clientOrderID string, account *db.HedgeAccountIdentity) (_ *HedgeOpenResult, err error) {
	submitted := false
	defer func() {
		if err != nil && !submitted {
			err = cex.NotSent(err)
		}
	}()
	venue = strings.ToLower(strings.TrimSpace(venue))
	side = strings.ToLower(strings.TrimSpace(side))
	clientOrderID = strings.TrimSpace(clientOrderID)

	if !supportedHedgeVenues[venue] {
		return nil, fmt.Errorf("unsupported hedge venue %q; supported: kraken_futures, coinbase_futures, binance_futures", venue)
	}
	if side != "short" && side != "long" {
		return nil, fmt.Errorf("side must be %q or %q, got %q", "short", "long", side)
	}
	if btcNotional <= 0 {
		return nil, fmt.Errorf("btc_notional must be greater than zero")
	}
	if cap := maxHedgeBTC(); !(btcNotional <= cap) {
		return nil, fmt.Errorf("btc_notional %.8f exceeds the configured per-order cap of %.8f BTC", btcNotional, cap)
	}
	key, resolvedAccount, err := s.resolveFuturesKeyForAccount(ctx, venue, account, false, true)
	if err != nil {
		return nil, err
	}
	resolvedInstrument := strings.ToUpper(strings.TrimSpace(instrument))
	if resolvedInstrument == "" {
		resolvedInstrument = s.ActiveHedgeInstrument(ctx, venue)
	}

	result := &HedgeOpenResult{
		Venue:         venue,
		Side:          side,
		BTCNotional:   btcNotional,
		ClientOrderID: clientOrderID,
		Account:       resolvedAccount,
		SubmittedAt:   time.Now().UTC().Format(time.RFC3339),
	}

	switch venue {
	case "kraken_futures":
		client := kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, key.APIKey, key.APISecret).WithInstrument(resolvedInstrument)
		submitted = true
		order, err := client.PlaceOrder(ctx, resolvedInstrument, side, btcNotional, clientOrderID)
		if err != nil {
			return nil, err
		}
		result.Instrument = order.Instrument
		result.OrderID = order.OrderID
		result.Status = order.Status
		result.Raw = order.Raw

	case "coinbase_futures":
		client := coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase)
		submitted = true
		order, err := client.PlaceOrder(ctx, resolvedInstrument, side, btcNotional, clientOrderID)
		if err != nil {
			return nil, err
		}
		result.Instrument = order.Instrument
		result.OrderID = order.OrderID
		result.Status = order.Status
		result.Raw = order.Raw

	case "binance_futures":
		client := binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(resolvedInstrument)
		if err := client.CheckPositionMode(ctx); err != nil {
			return nil, err
		}
		if err := client.EnsureIsolatedMargin(ctx, resolvedInstrument); err != nil {
			return nil, err
		}
		lev := int(clampHedgeLeverage(leverage))
		submitted = true
		order, err := client.PlaceOrder(ctx, resolvedInstrument, side, btcNotional, lev, clientOrderID)
		if err != nil {
			return nil, err
		}
		result.Instrument = order.Instrument
		result.OrderID = order.OrderID
		result.Status = order.Status
		result.Raw = order.Raw
	}

	// A nil-error open without an order id is a phantom fill: it would be recorded
	// as an open hedge and unlock withdrawal on an unhedged position. Fail here so
	// every present and future venue is held to the same receipt contract.
	if strings.TrimSpace(result.OrderID) == "" {
		return nil, fmt.Errorf("%s hedge open returned no order id (status=%q); treating as failure", venue, result.Status)
	}

	return result, nil
}

// HedgeCloseResult is the normalized result of closing a perpetual hedge
// position with a reduce-only order.
type HedgeCloseResult struct {
	Venue       string  `json:"venue"`
	Instrument  string  `json:"instrument"`
	Side        string  `json:"side"`
	BTCNotional float64 `json:"btc_notional"`
	OrderID     string  `json:"order_id"`
	// ClientOrderID is the per-trade idempotency key sent at placement, echoed
	// back so an ambiguous close can be reconciled by id (QueryHedgeOrder).
	ClientOrderID string                   `json:"client_order_id,omitempty"`
	Account       *db.HedgeAccountIdentity `json:"account,omitempty"`
	Status        string                   `json:"status"`
	SubmittedAt   string                   `json:"submitted_at"`
	// ReduceOnly is always true: a close must only shrink the position, never
	// grow or flip it — even when the requested size overshoots the live
	// position (partial fills, another trade's close, manual intervention).
	ReduceOnly bool            `json:"reduce_only"`
	Raw        json.RawMessage `json:"raw,omitempty"`
}

// CloseHedge closes a perpetual hedge position on the given futures venue with
// a reduce-only market order using the venue's active hedge instrument.
// Reduce-only closes deliberately ignore MAX_HEDGE_BTC so lowering a risk cap
// can never strand an already-open short.
func (s *Service) CloseHedge(ctx context.Context, venue, side string, btcNotional float64, clientOrderID string) (*HedgeCloseResult, error) {
	return s.CloseHedgeInstrument(ctx, venue, "", side, btcNotional, clientOrderID)
}

// CloseHedgeInstrument closes a perpetual hedge position on the exact recorded
// instrument (or the venue's active instrument when instrument is blank) with a
// reduce-only market order.
func (s *Service) CloseHedgeInstrument(ctx context.Context, venue, instrument, side string, btcNotional float64, clientOrderID string) (*HedgeCloseResult, error) {
	return s.CloseHedgeForAccount(ctx, venue, instrument, side, btcNotional, clientOrderID, nil)
}

// CloseHedgeForAccount closes a perpetual hedge position on the exact pinned
// instrument and exchange account. If multiple active futures credentials exist
// and no pinned account identity is supplied, it fails closed rather than
// closing on an arbitrary account.
func (s *Service) CloseHedgeForAccount(ctx context.Context, venue, instrument, side string, btcNotional float64, clientOrderID string, account *db.HedgeAccountIdentity) (*HedgeCloseResult, error) {
	venue = strings.ToLower(strings.TrimSpace(venue))
	side = strings.ToLower(strings.TrimSpace(side))
	clientOrderID = strings.TrimSpace(clientOrderID)

	if !supportedHedgeVenues[venue] {
		return nil, fmt.Errorf("unsupported hedge venue %q; supported: kraken_futures, coinbase_futures, binance_futures", venue)
	}
	if side != "short" && side != "long" {
		return nil, fmt.Errorf("side must be %q or %q, got %q", "short", "long", side)
	}
	if btcNotional <= 0 {
		return nil, fmt.Errorf("btc_notional must be greater than zero")
	}
	key, resolvedAccount, err := s.resolveFuturesKeyForAccount(ctx, venue, account, true, true)
	if err != nil {
		return nil, err
	}
	resolvedInstrument := strings.ToUpper(strings.TrimSpace(instrument))
	if resolvedInstrument == "" {
		resolvedInstrument = s.ActiveHedgeInstrument(ctx, venue)
	}

	result := &HedgeCloseResult{
		Venue:         venue,
		Side:          side,
		BTCNotional:   btcNotional,
		ClientOrderID: clientOrderID,
		Account:       resolvedAccount,
		SubmittedAt:   time.Now().UTC().Format(time.RFC3339),
		ReduceOnly:    true,
	}

	switch venue {
	case "kraken_futures":
		client := kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, key.APIKey, key.APISecret).WithInstrument(resolvedInstrument)
		order, err := client.CloseOrder(ctx, resolvedInstrument, side, btcNotional, clientOrderID)
		if err != nil {
			return nil, err
		}
		result.Instrument = order.Instrument
		result.OrderID = order.OrderID
		result.Status = order.Status
		result.Raw = order.Raw

	case "coinbase_futures":
		client := coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase)
		order, err := client.CloseOrder(ctx, resolvedInstrument, side, btcNotional, clientOrderID)
		if err != nil {
			return nil, err
		}
		result.Instrument = order.Instrument
		result.OrderID = order.OrderID
		result.Status = order.Status
		result.Raw = order.Raw

	case "binance_futures":
		client := binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(resolvedInstrument)
		order, err := client.CloseOrder(ctx, resolvedInstrument, side, btcNotional, clientOrderID)
		if err != nil {
			return nil, err
		}
		result.Instrument = order.Instrument
		result.OrderID = order.OrderID
		result.Status = order.Status
		result.Raw = order.Raw
	}

	// A nil-error close without an order id is a phantom fill: it would be
	// recorded as a closed hedge while the short is still open and accruing
	// losses. Fail here so every present and future venue is held to the same
	// receipt contract.
	if strings.TrimSpace(result.OrderID) == "" {
		return nil, fmt.Errorf("%s hedge close returned no order id (status=%q); treating as failure", venue, result.Status)
	}

	return result, nil
}

// QueryHedgeOrder returns the venue's record for one hedge order, by exchange
// order id or by the client order id sent at placement.
func (s *Service) QueryHedgeOrder(ctx context.Context, venue, orderID, clientOrderID string) (*HedgeOrderStatus, error) {
	return s.QueryHedgeOrderInstrument(ctx, venue, "", orderID, clientOrderID)
}

// QueryHedgeOrderInstrument queries one hedge order on the specified instrument
// (or the venue's active instrument when instrument is blank).
func (s *Service) QueryHedgeOrderInstrument(ctx context.Context, venue, instrument, orderID, clientOrderID string) (*HedgeOrderStatus, error) {
	return s.QueryHedgeOrderForAccount(ctx, venue, instrument, orderID, clientOrderID, nil)
}

// QueryHedgeOrderForAccount queries one hedge order on the pinned instrument
// and exchange account.
func (s *Service) QueryHedgeOrderForAccount(ctx context.Context, venue, instrument, orderID, clientOrderID string, account *db.HedgeAccountIdentity) (*HedgeOrderStatus, error) {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if !supportedHedgeVenues[venue] {
		return nil, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	if strings.TrimSpace(orderID) == "" && strings.TrimSpace(clientOrderID) == "" {
		return nil, fmt.Errorf("order id or client order id is required")
	}
	key, _, err := s.resolveFuturesKeyForAccount(ctx, venue, account, true, false)
	if err != nil {
		return nil, err
	}
	resolvedInstrument := strings.ToUpper(strings.TrimSpace(instrument))
	if resolvedInstrument == "" {
		resolvedInstrument = s.ActiveHedgeInstrument(ctx, venue)
	}

	var (
		status   *cex.FuturesOrderStatus
		queryErr error
	)
	switch venue {
	case "kraken_futures":
		status, queryErr = kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, key.APIKey, key.APISecret).WithInstrument(resolvedInstrument).QueryOrder(ctx, resolvedInstrument, orderID, clientOrderID)
	case "coinbase_futures":
		status, queryErr = coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase).QueryOrder(ctx, orderID, clientOrderID)
	case "binance_futures":
		status, queryErr = binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(resolvedInstrument).QueryOrder(ctx, resolvedInstrument, orderID, clientOrderID)
	}
	if queryErr != nil {
		return nil, queryErr
	}
	return &HedgeOrderStatus{
		Venue:         status.Venue,
		Instrument:    status.Instrument,
		OrderID:       status.OrderID,
		ClientOrderID: status.ClientOrderID,
		Side:          status.Side,
		Status:        status.Status,
		FilledBTC:     status.FilledBTC,
	}, nil
}

// HedgeSnapshot is the live, exchange-sourced state of the hedge instrument on a
// venue. Unlike HedgePositions (which reads our own DB), this reflects the venue's
// own books — so it can detect a position our records don't yet know about.
type HedgeSnapshot struct {
	Venue   string                   `json:"venue"`
	Side    string                   `json:"side"` // long|short|flat
	SizeBTC float64                  `json:"size_btc"`
	Account *db.HedgeAccountIdentity `json:"account,omitempty"`
}

// LiveHedgePosition queries the venue directly for the current hedge position
// on the venue's active hedge instrument.
func (s *Service) LiveHedgePosition(ctx context.Context, venue string) (*HedgeSnapshot, error) {
	return s.LiveHedgePositionForInstrument(ctx, venue, "")
}

// LiveHedgePositionForInstrument queries the venue directly for the current
// hedge position on the specified instrument (or active instrument if blank).
func (s *Service) LiveHedgePositionForInstrument(ctx context.Context, venue, instrument string) (*HedgeSnapshot, error) {
	return s.LiveHedgePositionForAccount(ctx, venue, instrument, nil)
}

// LiveHedgePositionForAccount queries the venue directly for the current hedge
// position on the pinned instrument and exchange account. When multiple active
// futures keys exist and no pinned account is supplied, it fails closed so
// settlement cannot misread a flat balance from another account.
func (s *Service) LiveHedgePositionForAccount(ctx context.Context, venue, instrument string, account *db.HedgeAccountIdentity) (*HedgeSnapshot, error) {
	return s.liveHedgePosition(ctx, venue, instrument, account, true)
}

func (s *Service) liveHedgePosition(ctx context.Context, venue, instrument string, account *db.HedgeAccountIdentity, requireUniqueIfUnpinned bool) (*HedgeSnapshot, error) {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if !supportedHedgeVenues[venue] {
		return nil, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	key, resolvedAccount, err := s.resolveFuturesKeyForAccount(ctx, venue, account, requireUniqueIfUnpinned, requireUniqueIfUnpinned)
	if err != nil {
		return nil, err
	}
	resolvedInstrument := strings.ToUpper(strings.TrimSpace(instrument))
	if resolvedInstrument == "" {
		resolvedInstrument = s.ActiveHedgeInstrument(ctx, venue)
	}

	var (
		update   cex.HedgePositionUpdate
		fetchErr error
	)
	switch venue {
	case "kraken_futures":
		update, fetchErr = kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, key.APIKey, key.APISecret).WithInstrument(resolvedInstrument).CurrentPosition(ctx)
	case "coinbase_futures":
		update, fetchErr = coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase).CurrentPosition(ctx)
	case "binance_futures":
		update, fetchErr = binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(resolvedInstrument).CurrentPosition(ctx)
	}
	if fetchErr != nil {
		return nil, fetchErr
	}
	side := strings.ToLower(strings.TrimSpace(update.Side))
	if side == "" {
		side = "flat"
	}
	return &HedgeSnapshot{Venue: venue, Side: side, SizeBTC: update.SizeBTC, Account: resolvedAccount}, nil
}

// StreamHedgePositions starts a venue position stream using the active
// database credential and configured hedge instrument.
func (s *Service) StreamHedgePositions(ctx context.Context, venue string) (<-chan cex.HedgePositionUpdate, error) {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if !supportedHedgeVenues[venue] {
		return nil, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	key, err := s.futuresKey(ctx, venue)
	if err != nil {
		return nil, err
	}
	instrument := s.ActiveHedgeInstrument(ctx, venue)
	switch venue {
	case "kraken_futures":
		return kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, key.APIKey, key.APISecret).WithInstrument(instrument).StreamPositions(ctx)
	case "coinbase_futures":
		return coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase).StreamPositions(ctx)
	case "binance_futures":
		return binance.NewFuturesClientWithBaseURL(s.cfg.BinanceFuturesBaseURL, key.APIKey, key.APISecret).WithSymbol(instrument).StreamPositions(ctx)
	default:
		return nil, fmt.Errorf("unsupported hedge venue %q", venue)
	}
}

// ResolveHedgeAccount resolves and pins the active futures API key and
// underlying exchange account identity (when retrievable) for venue. Callers
// should call this once at trade admission and thread the returned identity
// through pre-trade checks, hedge open, recovery, and hedge close.
func (s *Service) ResolveHedgeAccount(ctx context.Context, venue string) (*db.HedgeAccountIdentity, error) {
	venue = strings.ToLower(strings.TrimSpace(venue))
	if !supportedHedgeVenues[venue] {
		return nil, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	_, identity, err := s.resolveFuturesKeyForAccount(ctx, venue, nil, false, true)
	if err != nil {
		return nil, err
	}
	return identity, nil
}

func (s *Service) futuresKey(ctx context.Context, venue string) (db.APIKey, error) {
	switch venue {
	case "kraken_futures":
		_, key, err := s.activeKeyPreferringPermissions(ctx, "Kraken", false, PermHedgePositions)
		return key, err
	case "binance_futures":
		_, key, err := s.activeKeyPreferringPermissions(ctx, "Binance", false, PermHedgePositions)
		return key, err
	case "coinbase_futures":
		return s.coinbaseFuturesKey(ctx)
	default:
		return db.APIKey{}, fmt.Errorf("unsupported hedge venue %q", venue)
	}
}

func (s *Service) eligibleFuturesKeys(ctx context.Context, venue string) ([]db.APIKey, error) {
	var provider string
	switch venue {
	case "kraken_futures":
		provider = "Kraken"
	case "binance_futures":
		provider = "Binance"
	case "coinbase_futures":
		provider = "Coinbase"
	default:
		return nil, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	keys, err := s.repo.GetActiveAPIKeysForProvider(ctx, provider)
	if err != nil {
		return nil, err
	}
	var granted, fallback []db.APIKey
	for _, key := range keys {
		if strings.TrimSpace(key.APIKey) == "" || strings.TrimSpace(key.APISecret) == "" {
			continue
		}
		if venue == "coinbase_futures" && strings.TrimSpace(key.Passphrase) == "" {
			continue
		}
		perms := keyPermissionsMap(key)
		if perms != nil {
			if perms[PermHedgePositions] == PermGranted {
				granted = append(granted, key)
				continue
			}
			// Explicitly denied keys cannot trade futures on this venue; ignore
			// complementary spot-only keys when checking futures key uniqueness.
			if perms[PermHedgePositions] == PermDenied {
				continue
			}
		}
		fallback = append(fallback, key)
	}
	if len(granted) > 0 {
		return granted, nil
	}
	return fallback, nil
}

func (s *Service) probeFuturesAccountIdentity(ctx context.Context, venue string, key db.APIKey) (string, string, error) {
	switch venue {
	case "kraken_futures":
		info, err := kraken.NewFuturesClientWithBaseURL(s.cfg.KrakenFuturesBaseURL, key.APIKey, key.APISecret).CheckAPIKey(ctx)
		if err != nil {
			return "", "", err
		}
		if uid := strings.TrimSpace(info.AccountUID); uid != "" {
			return "kraken:" + uid, "kraken_futures_check", nil
		}
		return "", "", nil
	case "coinbase_futures":
		ids, err := coinbase.NewFuturesClientWithBaseURL(s.cfg.CoinbaseINTXBaseURL, key.APIKey, key.APISecret, key.Passphrase).ListPortfolios(ctx)
		if err != nil {
			return "", "", err
		}
		if len(ids) > 0 && strings.TrimSpace(ids[0]) != "" {
			return "coinbase_intx:" + strings.TrimSpace(ids[0]), "coinbase_intx_portfolio", nil
		}
		return "", "", nil
	case "binance_futures":
		// Binance USD-M Futures (/fapi/*) does not expose an account UID; only
		// Spot /api/v3/account returns uid. Avoid calling production Binance
		// Spot when tests configure only a mock Binance Futures base URL.
		if strings.TrimSpace(s.cfg.BinanceBaseURL) == "" && strings.TrimSpace(s.cfg.BinanceFuturesBaseURL) != "" {
			return "", "", nil
		}
		info, err := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret).AccountInfo(ctx)
		if err != nil {
			return "", "", err
		}
		if info != nil && info.UID > 0 {
			return fmt.Sprintf("binance:%d", info.UID), "binance_spot_account", nil
		}
		return "", "", nil
	default:
		return "", "", fmt.Errorf("unsupported hedge venue %q", venue)
	}
}

func (s *Service) identityForKey(ctx context.Context, venue string, key db.APIKey) *db.HedgeAccountIdentity {
	id := &db.HedgeAccountIdentity{
		APIKeyID:       key.ID,
		KeyFingerprint: db.APIKeyFingerprint(key.APIKey),
	}
	if accountID, source, err := s.probeFuturesAccountIdentity(ctx, venue, key); err == nil && accountID != "" {
		id.AccountID = accountID
		id.AccountIDSource = source
	}
	return id
}

func (s *Service) resolveFuturesKeyForAccount(ctx context.Context, venue string, pinned *db.HedgeAccountIdentity, requireUniqueIfUnpinned, probeIdentity bool) (db.APIKey, *db.HedgeAccountIdentity, error) {
	if pinned == nil || !pinned.IsPinned() {
		if requireUniqueIfUnpinned {
			eligible, err := s.eligibleFuturesKeys(ctx, venue)
			if err != nil {
				return db.APIKey{}, nil, err
			}
			if len(eligible) > 1 {
				// Multiple active futures keys exist and the trade did not pin
				// an account identity. Only proceed if every key proves the
				// exact same underlying exchange account.
				var commonAccountID, commonSource string
				for i, k := range eligible {
					accountID, source, probeErr := s.probeFuturesAccountIdentity(ctx, venue, k)
					if probeErr != nil || accountID == "" {
						return db.APIKey{}, nil, fmt.Errorf("%w: %d active %s futures keys exist and trade has no pinned account identity (unable to verify keys share one underlying account)", ErrHedgeAccountIdentityMismatch, len(eligible), venue)
					}
					if i == 0 {
						commonAccountID, commonSource = accountID, source
					} else if accountID != commonAccountID {
						return db.APIKey{}, nil, fmt.Errorf("%w: %d active %s futures keys belong to different exchange accounts (%s vs %s) and trade has no pinned account identity", ErrHedgeAccountIdentityMismatch, len(eligible), venue, commonAccountID, accountID)
					}
				}
				return eligible[0], &db.HedgeAccountIdentity{
					APIKeyID:        eligible[0].ID,
					KeyFingerprint:  db.APIKeyFingerprint(eligible[0].APIKey),
					AccountID:       commonAccountID,
					AccountIDSource: commonSource,
				}, nil
			}
		}
		key, err := s.futuresKey(ctx, venue)
		if err != nil {
			return db.APIKey{}, nil, err
		}
		if !probeIdentity {
			return key, &db.HedgeAccountIdentity{
				APIKeyID:       key.ID,
				KeyFingerprint: db.APIKeyFingerprint(key.APIKey),
			}, nil
		}
		return key, s.identityForKey(ctx, venue, key), nil
	}

	eligible, err := s.eligibleFuturesKeys(ctx, venue)
	if err != nil {
		return db.APIKey{}, nil, err
	}
	if len(eligible) == 0 {
		return db.APIKey{}, nil, fmt.Errorf("%w: no active %s futures API keys available for pinned account", ErrHedgeAccountIdentityMismatch, venue)
	}

	pinnedFP := strings.TrimSpace(pinned.KeyFingerprint)
	pinnedAccountID := strings.TrimSpace(pinned.AccountID)

	// 1. Prefer the exact pinned API key (verifying its fingerprint if recorded
	// so an in-place credential overwrite cannot silently switch accounts).
	for _, key := range eligible {
		keyMatch := false
		if pinned.APIKeyID > 0 {
			keyMatch = key.ID == pinned.APIKeyID
			if keyMatch && pinnedFP != "" && db.APIKeyFingerprint(key.APIKey) != pinnedFP {
				keyMatch = false
			}
		} else if pinnedFP != "" {
			keyMatch = db.APIKeyFingerprint(key.APIKey) == pinnedFP
		}
		if !keyMatch {
			continue
		}
		if pinnedAccountID != "" {
			accountID, source, probeErr := s.probeFuturesAccountIdentity(ctx, venue, key)
			if probeErr != nil || accountID == "" {
				return db.APIKey{}, nil, fmt.Errorf("%w: cannot verify underlying %s account identity for pinned key %d (expected %s): %v", ErrHedgeAccountIdentityMismatch, venue, key.ID, pinnedAccountID, probeErr)
			}
			if accountID != pinnedAccountID {
				return db.APIKey{}, nil, fmt.Errorf("%w: pinned %s key %d resolved to account %s, expected %s", ErrHedgeAccountIdentityMismatch, venue, key.ID, accountID, pinnedAccountID)
			}
			return key, &db.HedgeAccountIdentity{
				APIKeyID:        key.ID,
				KeyFingerprint:  db.APIKeyFingerprint(key.APIKey),
				AccountID:       accountID,
				AccountIDSource: source,
			}, nil
		}
		return key, &db.HedgeAccountIdentity{
			APIKeyID:        key.ID,
			KeyFingerprint:  db.APIKeyFingerprint(key.APIKey),
			AccountID:       pinned.AccountID,
			AccountIDSource: pinned.AccountIDSource,
		}, nil
	}

	// 2. Pinned key was rotated/deactivated/overwritten: allow a replacement
	// key ONLY when both the trade and the replacement key prove the exact same
	// underlying exchange account identity.
	if pinnedAccountID == "" {
		return db.APIKey{}, nil, fmt.Errorf("%w: pinned %s API key %d is no longer active and no verified underlying account identity was recorded; refusing to switch credentials", ErrHedgeAccountIdentityMismatch, venue, pinned.APIKeyID)
	}
	for _, key := range eligible {
		accountID, source, probeErr := s.probeFuturesAccountIdentity(ctx, venue, key)
		if probeErr != nil || accountID == "" {
			continue
		}
		if accountID == pinnedAccountID {
			return key, &db.HedgeAccountIdentity{
				APIKeyID:        key.ID,
				KeyFingerprint:  db.APIKeyFingerprint(key.APIKey),
				AccountID:       accountID,
				AccountIDSource: source,
			}, nil
		}
	}
	return db.APIKey{}, nil, fmt.Errorf("%w: no active %s API key matches pinned account %s; refusing to operate on a different account", ErrHedgeAccountIdentityMismatch, venue, pinnedAccountID)
}

// coinbaseFuturesKey prefers an INTX passphrase key that granted hedge_positions on
// the last health check, then any passphrase key, matching Kraken's dual-key model.
func (s *Service) coinbaseFuturesKey(ctx context.Context) (db.APIKey, error) {
	keys, err := s.repo.GetActiveAPIKeysForProvider(ctx, "Coinbase")
	if err != nil {
		return db.APIKey{}, err
	}
	var fallback db.APIKey
	foundFallback := false
	for _, key := range keys {
		if strings.TrimSpace(key.APIKey) == "" || strings.TrimSpace(key.APISecret) == "" {
			continue
		}
		if strings.TrimSpace(key.Passphrase) == "" {
			continue
		}
		if !foundFallback {
			fallback = key
			foundFallback = true
		}
		if keyGrantsPermission(key, PermHedgePositions) {
			return key, nil
		}
	}
	if foundFallback {
		return fallback, nil
	}
	return db.APIKey{}, fmt.Errorf("no Coinbase International (INTX) API key (key+secret+passphrase) configured for Coinbase")
}

func (s *Service) firstActiveKey(ctx context.Context, rawProvider string) (string, db.APIKey, error) {
	return s.activeKeyPreferringPermissions(ctx, rawProvider, false)
}

// spotAPIKey returns credentials suitable for Kraken/Binance/Coinbase spot endpoints.
// For Kraken, prefers keys that granted a spot permission on the last health check and
// skips futures-only keys so hedge credentials are not used for Balance/Withdraw.
func (s *Service) spotAPIKey(ctx context.Context, rawProvider string) (string, db.APIKey, error) {
	return s.activeKeyPreferringPermissions(ctx, rawProvider, true,
		PermFetchDepositAddress, PermSpotTrading, PermReadBalances, PermWithdraw)
}

// spotAPIKeyFor chooses the active key whose latest permission result matches
// the operation being performed. This lets complementary keys collectively
// make a provider eligible without assuming one key grants every capability.
func (s *Service) spotAPIKeyFor(ctx context.Context, rawProvider string, permission string) (string, db.APIKey, error) {
	if b, ok := ctx.Value(spotBindingKey{}).(SpotBinding); ok {
		return s.boundKey(ctx, rawProvider, permission, b)
	}
	return s.activeKeyPreferringPermissions(ctx, rawProvider, true, permission)
}

func (s *Service) activeKeyPreferringPermissions(ctx context.Context, rawProvider string, skipKrakenFuturesOnly bool, preferred ...string) (string, db.APIKey, error) {
	provider, err := CanonicalProvider(rawProvider)
	if err != nil {
		return "", db.APIKey{}, err
	}
	keys, err := s.repo.GetActiveAPIKeysForProvider(ctx, provider)
	if err != nil {
		return "", db.APIKey{}, err
	}
	if len(keys) == 0 {
		return "", db.APIKey{}, fmt.Errorf("no active API keys configured for %s", provider)
	}

	var fallback db.APIKey
	foundFallback := false
	for _, key := range keys {
		if strings.TrimSpace(key.APIKey) == "" || strings.TrimSpace(key.APISecret) == "" {
			continue
		}
		if skipKrakenFuturesOnly && provider == "Kraken" && isKrakenFuturesOnlyKey(key) {
			continue
		}
		// Coinbase INTX credentials have a passphrase and cannot authenticate CDP
		// App/Advanced Trade operations. Keep them independent from the retail key.
		if skipKrakenFuturesOnly && provider == "Coinbase" && strings.TrimSpace(key.Passphrase) != "" {
			continue
		}
		if !foundFallback {
			fallback = key
			foundFallback = true
		}
		if len(preferred) == 0 {
			return provider, key, nil
		}
		for _, perm := range preferred {
			if keyGrantsPermission(key, perm) {
				return provider, key, nil
			}
		}
	}
	if foundFallback {
		return provider, fallback, nil
	}
	if skipKrakenFuturesOnly && provider == "Kraken" {
		// Only futures-only keys remain; fall back so callers still get a clear API error.
		for _, key := range keys {
			if strings.TrimSpace(key.APIKey) != "" && strings.TrimSpace(key.APISecret) != "" {
				return provider, key, nil
			}
		}
	}
	return "", db.APIKey{}, fmt.Errorf("active %s API key is missing credentials", provider)
}

func keyPermissionsMap(key db.APIKey) map[string]string {
	raw := bytes.TrimSpace(key.Permissions)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var perms map[string]string
	if err := json.Unmarshal(raw, &perms); err != nil {
		return nil
	}
	return perms
}

func keyGrantsPermission(key db.APIKey, permission string) bool {
	return keyPermissionsMap(key)[permission] == PermGranted
}

func isKrakenFuturesOnlyKey(key db.APIKey) bool {
	perms := keyPermissionsMap(key)
	if perms == nil || perms[PermHedgePositions] != PermGranted {
		return false
	}
	for _, perm := range []string{PermFetchDepositAddress, PermSpotTrading, PermReadBalances, PermWithdraw} {
		if perms[perm] == PermGranted {
			return false
		}
	}
	return true
}

func balancesFromBinance(balances []binance.SpotBalance) *BalancesResponse {
	resp := &BalancesResponse{
		Fiat:   []AssetBalance{},
		Assets: []AssetBalance{},
		Source: "binance",
	}
	for _, row := range balances {
		available, err := strconv.ParseFloat(strings.TrimSpace(row.Free), 64)
		if err != nil {
			continue
		}
		locked, err := strconv.ParseFloat(strings.TrimSpace(row.Locked), 64)
		if err != nil {
			locked = 0
		}
		total := available + locked
		if total <= 0 {
			continue
		}
		asset := strings.ToUpper(strings.TrimSpace(row.Asset))
		entry := AssetBalance{
			Asset:     asset,
			Available: available,
			Total:     total,
		}
		resp.Assets = append(resp.Assets, entry)
		if isBitcoinAsset(asset) {
			copy := entry
			resp.Bitcoin = &copy
			continue
		}
		if isFiatAsset(asset) {
			resp.Fiat = append(resp.Fiat, entry)
		}
	}
	return resp
}

func balancesFromCoinbase(accounts []coinbase.Account) *BalancesResponse {
	resp := &BalancesResponse{
		Fiat:   []AssetBalance{},
		Assets: []AssetBalance{},
		Source: "coinbase",
	}
	for _, account := range accounts {
		if !account.Active {
			continue
		}
		availableRaw := strings.TrimSpace(account.AvailableBalance.Value)
		available := 0.0
		if availableRaw != "" {
			parsed, err := strconv.ParseFloat(availableRaw, 64)
			if err != nil {
				continue
			}
			available = parsed
		}
		held, err := strconv.ParseFloat(strings.TrimSpace(account.Hold.Value), 64)
		if err != nil {
			held = 0
		}
		total := available + held
		asset := strings.ToUpper(strings.TrimSpace(account.Currency))
		entry := AssetBalance{
			Asset:     asset,
			Available: available,
			Total:     total,
		}
		if total > 0 {
			resp.Assets = append(resp.Assets, entry)
		}
		if isBitcoinAsset(asset) {
			copy := entry
			resp.Bitcoin = &copy
			continue
		}
		if isFiatAsset(asset) {
			resp.Fiat = append(resp.Fiat, entry)
		}
	}
	return resp
}

func balancesFromKraken(balances kraken.Balance) *BalancesResponse {
	resp := &BalancesResponse{
		Fiat:   []AssetBalance{},
		Assets: []AssetBalance{},
		Source: "kraken",
	}
	for asset, amountRaw := range balances {
		amount, err := strconv.ParseFloat(amountRaw, 64)
		if err != nil || amount <= 0 {
			continue
		}
		normalized := normalizeKrakenAsset(asset)
		entry := AssetBalance{
			Asset:     normalized,
			Available: amount,
			Total:     amount,
		}
		resp.Assets = append(resp.Assets, entry)
		if isBitcoinAsset(normalized) {
			if resp.Bitcoin == nil || entry.Total > resp.Bitcoin.Total {
				copy := entry
				resp.Bitcoin = &copy
			}
			continue
		}
		if isFiatAsset(normalized) {
			resp.Fiat = append(resp.Fiat, entry)
		}
	}
	return resp
}

func hedgePositionFromTransaction(tx db.Transaction) HedgePosition {
	position := HedgePosition{
		TransactionID: tx.ID,
		Status:        string(tx.Status),
		Direction:     tx.Direction,
		Venue:         string(tx.CexHedgingPosition),
		SizeBTC:       tx.CexBitcoinAmount,
		Fee:           tx.CexCounterPositionFee,
		OpenDetails:   tx.CexCounterPositionOpenDetails,
		CloseDetails:  tx.CexCounterPositionCloseDetails,
	}
	if !tx.CreatedAt.IsZero() {
		position.OpenedAt = tx.CreatedAt.UTC().Format(time.RFC3339)
	}
	if tx.TransactionComplete && !tx.UpdatedAt.IsZero() {
		position.ClosedAt = tx.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if hasJSONData(tx.CexCounterPositionOpenDetails) {
		var details map[string]any
		if err := json.Unmarshal(tx.CexCounterPositionOpenDetails, &details); err == nil {
			if instrument, ok := details["instrument"].(string); ok {
				position.Instrument = instrument
			}
			if venue, ok := details["venue"].(string); ok && position.Venue == "" {
				position.Venue = venue
			}
		}
	}
	return position
}

func hasJSONData(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func normalizeKrakenAsset(asset string) string {
	switch strings.ToUpper(strings.TrimSpace(asset)) {
	case "XXBT", "XBT":
		return "BTC"
	case "ZEUR":
		return "EUR"
	case "ZUSD":
		return "USD"
	case "ZGBP":
		return "GBP"
	case "ZCHF":
		return "CHF"
	default:
		return strings.TrimPrefix(strings.ToUpper(asset), "Z")
	}
}

func isBitcoinAsset(asset string) bool {
	switch strings.ToUpper(strings.TrimSpace(asset)) {
	case "BTC", "XBT", "XXBT":
		return true
	default:
		return false
	}
}

// WhitelistedLNDWithdrawAddress returns the first on-chain address that appears in
// both the LND wallet and the CEX's whitelisted withdrawal addresses. This is the
// address that must be used for the CEX withdrawal — a freshly generated address
// would be unknown to the CEX whitelist and the withdrawal would be rejected.
func (s *Service) WhitelistedLNDWithdrawAddress(ctx context.Context, rawProvider string) (string, error) {
	if s.lnd == nil {
		return "", fmt.Errorf("LND wallet not available; cannot determine whitelisted withdrawal address")
	}
	provider, err := CanonicalProvider(rawProvider)
	if err != nil {
		return "", err
	}

	walletProps, err := s.lnd.ListWalletAddresses(ctx)
	if err != nil {
		return "", fmt.Errorf("fetching LND wallet addresses: %w", err)
	}
	walletAddrs := make([]string, len(walletProps))
	for i, p := range walletProps {
		walletAddrs[i] = p.Address
	}
	if provider == "Coinbase" {
		primary, err := s.coinbasePrimaryWalletAddress()
		if err != nil {
			return "", err
		}
		if MatchWhitelistedLNDAddress(walletAddrs, []string{primary}) == "" {
			return "", fmt.Errorf("stored Primary wallet address is not owned by the current LND wallet")
		}
		return primary, nil
	}

	addrs, err := s.WithdrawalAddresses(ctx, provider)
	if err != nil {
		return "", fmt.Errorf("fetching %s withdrawal whitelist: %w", provider, err)
	}
	cexAddrs := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Whitelisted {
			cexAddrs = append(cexAddrs, a.Address)
		}
	}
	if matched := MatchWhitelistedLNDAddress(walletAddrs, cexAddrs); matched != "" {
		return matched, nil
	}
	return "", fmt.Errorf(
		"no whitelisted %s withdrawal address matches the current LND wallet; add an LND on-chain address to the %s withdrawal whitelist before trading",
		provider, provider,
	)
}

// WithdrawSpotToLND initiates an on-chain BTC withdrawal from the CEX to the given
// LND wallet address. lndAddress must already be on the CEX's withdrawal whitelist —
// use WhitelistedLNDWithdrawAddress to obtain it. amountBTC is the net BTC to
// withdraw (typically SpotOrderResult.Execution.FilledBTC).
//
// An error leaves the result unknown unless it carries cex.ErrNotSent or
// cex.ErrRefused.
func (s *Service) WithdrawSpotToLND(ctx context.Context, rawProvider string, amountBTC float64, lndAddress, clientRequestID string) (_ *lnd.WithdrawFromExchangeResult, err error) {
	submitted := false
	defer func() {
		if err != nil && !submitted {
			err = cex.NotSent(err)
		}
	}()
	if amountBTC <= 0 {
		return nil, fmt.Errorf("withdraw amount must be greater than zero")
	}
	if strings.TrimSpace(lndAddress) == "" {
		return nil, fmt.Errorf("lnd address is required")
	}
	if s.lnd == nil {
		return nil, fmt.Errorf("LND wallet not available")
	}

	provider, key, err := s.spotAPIKeyFor(ctx, rawProvider, PermWithdraw)
	if err != nil {
		return nil, err
	}

	binding, ok := ctx.Value(spotBindingKey{}).(SpotBinding)
	if !ok {
		return nil, fmt.Errorf("missing withdrawal credential and network fee binding")
	}
	amount := strconv.FormatFloat(amountBTC, 'f', 8, 64)
	// Every submission must belong to a durable trade intent.
	clientRequestID = strings.TrimSpace(clientRequestID)
	if clientRequestID == "" {
		return nil, fmt.Errorf("a stable withdrawal request id is required")
	}

	switch strings.ToLower(provider) {
	case "binance":
		client := binance.NewClient(s.cfg.BinanceBaseURL, key.APIKey, key.APISecret)
		// A BTC-denominated commission can reduce the withdrawal after the fill.
		sats, err := withdrawalSats(amountBTC)
		if err != nil {
			return nil, err
		}

		// amountBTC already excludes the actual spot commission.
		if err := client.CheckBTCWithdrawal(ctx, sats, &binance.WithdrawalBudget{MaxNetworkFeeSat: binding.MaxNetworkFeeSat}); err != nil {
			return nil, err
		}
		bridge := lnd.NewWalletExchangeBridge(s.lnd, lnd.NewBinanceBridge(client))
		submitted = true
		return bridge.WithdrawFromExchangeToLND(ctx, lnd.WithdrawFromExchangeRequest{
			Coin:            "BTC",
			Network:         "BTC",
			Amount:          amount,
			LNDDestination:  lndAddress,
			ClientRequestID: clientRequestID,
		})
	case "kraken":
		client := kraken.NewClient(s.cfg.KrakenBaseURL, key.APIKey, key.APISecret)
		rows, err := client.GetWithdrawAddresses(ctx, "XBT")
		if err != nil {
			return nil, fmt.Errorf("kraken: list withdrawal addresses: %w", err)
		}
		withdrawKey, err := krakenWithdrawKeyForAddress(rows, lndAddress)
		if err != nil {
			return nil, err
		}
		bridge := lnd.NewWalletExchangeBridge(s.lnd, lnd.NewKrakenBridge(
			client,
			map[string]string{"XBT": "Bitcoin"},
			nil,
			nil,
			nil,
		))
		submitted = true
		return bridge.WithdrawFromExchangeToLND(ctx, lnd.WithdrawFromExchangeRequest{
			Coin:            "XBT",
			Network:         "Bitcoin",
			Amount:          amount,
			LNDDestination:  lndAddress,
			ClientRequestID: clientRequestID,
			AddressTag:      withdrawKey,
		})
	case "coinbase":
		beneficiaryName, beneficiaryCountry, err := s.coinbaseBeneficiary(ctx)
		if err != nil {
			return nil, fmt.Errorf("coinbase: withdrawal beneficiary: %w", err)
		}
		idem := coinbase.StableIdempotencyKey(clientRequestID)
		client := coinbase.NewClient(s.cfg.CoinbaseBaseURL, key.APIKey, key.APISecret)
		submitted = true
		tx, err := client.SendMoney(ctx, coinbase.SendMoneyRequest{
			To: lndAddress, AmountBTC: amount, IdempotencyKey: idem,
			BeneficiaryName: beneficiaryName, BeneficiaryCountry: beneficiaryCountry,
		})
		if err != nil {
			return nil, err
		}
		return &lnd.WithdrawFromExchangeResult{
			Exchange: "coinbase", WithdrawalID: tx.ID, WalletAddress: lndAddress,
			ClientRequestID: idem,
		}, nil
	default:
		return nil, fmt.Errorf("CEX→LND withdrawal not yet supported for %s", provider)
	}
}

func (s *Service) coinbaseBeneficiary(ctx context.Context) (string, string, error) {
	repo, ok := s.repo.(coinbaseBeneficiaryRepository)
	if !ok {
		return "", "", fmt.Errorf("beneficiary repository is unavailable")
	}
	return repo.GetWithdrawalBeneficiary(ctx)
}

func (s *Service) coinbasePrimaryWalletAddress() (string, error) {
	repo, ok := s.repo.(primaryWalletRepository)
	if !ok {
		return "", fmt.Errorf("primary wallet repository is unavailable")
	}
	wallet, err := repo.GetPrimaryWalletAddress()
	if err != nil {
		return "", fmt.Errorf("load stored Primary wallet address: %w", err)
	}
	if wallet == nil || strings.TrimSpace(wallet.Address) == "" {
		return "", fmt.Errorf("stored Primary wallet address is missing")
	}
	return strings.TrimSpace(wallet.Address), nil
}

func krakenWithdrawKeyForAddress(rows []kraken.WithdrawAddress, lndAddress string) (string, error) {
	target := strings.ToLower(strings.TrimSpace(lndAddress))
	if target == "" {
		return "", fmt.Errorf("kraken: lnd address is required")
	}
	var key string
	var matches int
	for _, row := range rows {
		if !row.Verified || strings.TrimSpace(row.Address) == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(row.Address), target) {
			matches++
			key = strings.TrimSpace(row.Key)
		}
	}
	if matches == 0 {
		return "", fmt.Errorf("kraken: no verified withdrawal address matches %q", lndAddress)
	}
	if matches > 1 {
		return "", fmt.Errorf("kraken: ambiguous withdrawal keys for address %q", lndAddress)
	}
	if key == "" {
		return "", fmt.Errorf("kraken: withdrawal key missing for address %q", lndAddress)
	}
	return key, nil
}

func isFiatAsset(asset string) bool {
	switch strings.ToUpper(strings.TrimSpace(asset)) {
	case "EUR", "USD", "GBP", "CHF", "USDT", "USDC", "CAD", "AUD", "JPY":
		return true
	default:
		return false
	}
}
