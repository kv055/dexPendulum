// Package pretrade contains the pre-trade validation contract, dependency
// interfaces, and checker implementation used by the taker controller.
package pretrade

import (
	"context"
	"fmt"
	"strings"
	"time"

	"dexTakerController/internal/db"
)

const (
	TradeModeHedgefullSingleCollateral = "hedgefull_single_collateral"
	TradeModeHedgelessDoubleCollateral = "hedgeless_double_collateral"
	LightningLiquidityOwnChannels      = "own_channels"
	LightningLiquidityLSPChannel       = "lsp_channel"
)

// SpotBudget binds the quoted economics to the normalized BTC lot.
type SpotBudget struct {
	QuantityBTC      float64
	MaxPrice         float64
	MaxDebitFiat     float64
	MaxCommissionBTC float64
	MaxNetworkFeeBTC float64
	// WithdrawBTC is what leaves the exchange in the end, if this order buys only a part.
	WithdrawBTC float64
}

// Params is the complete input to a pre-trade policy evaluation. MarketSide is
// deliberately neutral so the same checker contract can serve bid and ask
// execution as ask-side trading is added.
type Params struct {
	Provider        string
	FiatCurrency    string
	RequiredCapital float64
	PaymentMethod   string
	PaymentMethods  []string
	Dex             string
	MarketSide      string
	// Settlement is Unified API's selected method (onchain_direct,
	// onchain_hub, or onchain_swap). Empty retains legacy DEX-derived checks.
	Settlement string
	TradeMode  string
	HedgeVenue string
	// HedgeInstrument optionally pins the perpetual contract (e.g. BTCUSDC)
	// resolved at trade start so pre-trade margin checks and execution always
	// inspect the same contract even if operator policy changes mid-trade.
	HedgeInstrument string
	// HedgeAccount optionally pins the futures API key / underlying exchange
	// account resolved at trade start so margin checks inspect the exact
	// account that will open and close the hedge.
	HedgeAccount         *db.HedgeAccountIdentity
	RequiredBTCLiquidity float64
	// RoutingFeeAllowanceSat is reserved in addition to the expected invoice
	// amount so a zero-fee Lightning payment cannot slip through pre-trade.
	RoutingFeeAllowanceSat int64
	// LightningLiquiditySource is selected from transactional_liquidity_settings
	// for the current check. It is relevant only to Lightning routes; an empty
	// value retains the safe own-channel default for legacy callers.
	LightningLiquiditySource string
	// SpotClientOrderID is an optional per-trade/per-refill idempotency key sent
	// to spot venues that support client order ids (e.g. Binance) so ambiguous
	// responses can be reconciled instead of double-buying.
	SpotClientOrderID string
	// QuotedReferencePrice is the fiat-per-BTC reference price from the resolved
	// route quote, used for live slippage checks before placing market spot buys
	// and for futures initial-margin checks.
	QuotedReferencePrice float64
	SpotBudget           SpotBudget
	// HedgeNotionalBTC and HedgeLeverage carry the hedge leg sizing for
	// hedgefull pre-trade margin checks before committing spot capital.
	HedgeNotionalBTC float64
	HedgeLeverage    float64
}

// CheckResult is the outcome of one named check.
type CheckResult struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Passed bool   `json:"passed"`
	// Status is "passed", "failed" or "skipped". Skipped checks did not pass
	// but do not block the trade (see CheckResult.Blocking).
	Status  string `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
}

// Report is the complete result of a policy evaluation.
type Report struct {
	OK                    bool          `json:"ok"`
	Checks                []CheckResult `json:"checks"`
	LNDWithdrawAddress    string        `json:"lnd_withdraw_address,omitempty"`
	ResolvedPaymentMethod string        `json:"resolved_payment_method,omitempty"`
	LSPHealthy            bool          `json:"lsp_healthy"`
	UsableInboundSat      int64         `json:"usable_inbound_sat"`
	UsableOutboundSat     int64         `json:"usable_outbound_sat"`
	// LightningLiquiditySource identifies the channel policy actually evaluated.
	// It is omitted for routes that do not require Lightning.
	LightningLiquiditySource string    `json:"lightning_liquidity_source,omitempty"`
	SwapRequired             bool      `json:"swap_required"`
	RequiredLightningSat     int64     `json:"required_lightning_sat"`
	SwapShortfallSat         int64     `json:"swap_shortfall_sat"`
	ExpectedLockupSat        int64     `json:"expected_lockup_sat"`
	EstimatedFundingFeeSat   int64     `json:"estimated_funding_fee_sat"`
	QuoteExpiresAt           time.Time `json:"quote_expires_at,omitempty"`
	ConfirmedOnchainSat      int64     `json:"confirmed_onchain_sat"`
	BlockingReason           string    `json:"blocking_reason,omitempty"`
}

// Checker is the dependency used by execution flows. Run returns all checks
// for UI/observability; RunAll is the fail-fast-at-the-boundary convenience
// method used immediately before placing an order.
type Checker interface {
	Run(context.Context, Params) Report
	RunAll(context.Context, Params) error
}

func NormalizeTradeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case TradeModeHedgelessDoubleCollateral, "hedgeless":
		return TradeModeHedgelessDoubleCollateral
	default:
		return TradeModeHedgefullSingleCollateral
	}
}

func ParseTradeMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", TradeModeHedgefullSingleCollateral, "hedgefull":
		return TradeModeHedgefullSingleCollateral, nil
	case TradeModeHedgelessDoubleCollateral, "hedgeless":
		return TradeModeHedgelessDoubleCollateral, nil
	default:
		return "", fmt.Errorf("unsupported trade_mode %q", raw)
	}
}
