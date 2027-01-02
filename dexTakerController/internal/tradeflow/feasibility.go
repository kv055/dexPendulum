package tradeflow

import (
	"context"
	"fmt"
	"math"
	"strings"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/pretrade"
)

func (tf *TradeFlow) WithTradeLimits(limits db.TradeLimits) *TradeFlow {
	tf.minProfitMinor = limits.MinProfitMinor
	tf.maxTradeBTC = limits.MaxBTC
	tf.tradeLimitsConfigured = true
	return tf
}

func swapOverheadSat(report *pretrade.Report) int64 {
	if report == nil || !report.SwapRequired {
		return 0
	}
	return max(0, report.ExpectedLockupSat+report.EstimatedFundingFeeSat-report.SwapShortfallSat)
}

// Use the same sizing calculation for confirmation, the initial buy, and
// the pre-funded wallet's replacement purchase. No hedge is rounded up.
func (tf *TradeFlow) normalizedSpot(ctx context.Context, order Order, report *pretrade.Report) (float64, error) {
	if order.TradeMode == pretrade.TradeModeHedgelessDoubleCollateral {
		return tf.normalizedRefill(ctx, order, swapOverheadSat(report))
	}
	amount := order.BTCAmount
	if plan := order.BisqPlan; plan != nil && plan.TotalToPaySats > 0 {
		amount = float64(plan.TotalToPaySats) / 1e8
	} else if order.ResolvedRoute != nil && order.ResolvedRoute.UsesLightning() {
		amount = math.Max(amount, order.RequiredBTCLiquidity)
	}
	if report != nil && report.SwapRequired {
		amount += float64(swapOverheadSat(report))/1e8 + order.SwapSafetyHeadroomBTC
	}
	return tf.normalizedPurchase(ctx, order, amount)
}

// normalizedRefill is what a trade without a hedge buys back at most: the sale and every
// fee on the way, without collateral that the DEX returns.
func (tf *TradeFlow) normalizedRefill(ctx context.Context, order Order, swapOverhead int64) (float64, error) {
	amount := math.Max(order.BTCAmount, order.RequiredBTCLiquidity-order.SecurityDepositBTC)
	if order.BisqPlan == nil {
		amount += dexaccount.SatsToBTC(order.ResolvedRoute.HubFundingFeeSats())
	}
	if strings.EqualFold(order.Dex, "robosats") {
		return tf.normalizedRoboRefill(ctx, order, dexaccount.BTCToSats(amount), order.RoutingFeeAllowanceSat, swapOverhead)
	}
	if plan := order.BisqPlan; plan != nil {
		// Reserve the LND send and the return of the seller deposit.
		amount += float64(plan.MaxFundingFeeSats) / 1e8
		if plan.SecurityDepositSats > 0 {
			amount += float64(max(plan.MiningFeeSats, plan.MaxFundingFeeSats)) / 1e8
		}
	}
	return tf.normalizedPurchase(ctx, order, amount+float64(swapOverhead)/1e8)
}

// Use the same satoshi sum before commission and lot rounding in preview
// (maximum allowed fees) and recovery (the funded session's fee budget).
func (tf *TradeFlow) normalizedRoboRefill(ctx context.Context, order Order, escrow, fees, overhead int64) (float64, error) {
	if escrow <= 0 || fees < 0 || overhead < 0 || fees > math.MaxInt64-escrow || overhead > math.MaxInt64-escrow-fees {
		return 0, fmt.Errorf("invalid RoboSats refill amounts")
	}
	return tf.normalizedPurchase(ctx, order, float64(escrow+fees+overhead)/1e8)
}

func (tf *TradeFlow) normalizedPurchase(ctx context.Context, order Order, amount float64) (float64, error) {
	amount += order.CEXWithdrawalFeeBTC
	amount += spotFeeReserveBTC(order, amount)
	if normalizer, ok := tf.svc.(spotSizeNormalizer); ok {
		return normalizer.NormalizeSpotSize(ctx, order.Provider, order.FiatCurrency, amount)
	}
	return amount, nil
}

func (tf *TradeFlow) plannedSpot(ctx context.Context, order Order, report *pretrade.Report) (float64, error) {
	amount, err := tf.normalizedSpot(ctx, order, report)
	if err != nil {
		return 0, err
	}
	return amount, tf.checkSpotSize(ctx, order, amount)
}

// CheckFeasibility is read-only. The locked admission and execution checks
// still run because limits, filters, network fees and prices can change.
func (tf *TradeFlow) CheckFeasibility(ctx context.Context, order Order, report *pretrade.Report) error {
	order.MinProfitMinor = max(order.MinProfitMinor, tf.minProfitMinor)
	if pauser, ok := tf.store.(interface {
		IsNewTradesPaused(context.Context) (bool, error)
	}); ok {
		if paused, err := pauser.IsNewTradesPaused(ctx); err != nil {
			return err
		} else if paused {
			return db.ErrNewTradesPaused
		}
	}
	if !positiveFinite(tf.maxTradeBTC) || order.ResolvedRoute == nil || !positiveFinite(order.BTCAmount) {
		return fmt.Errorf("trade size or exposure limit unavailable")
	}
	exposure, err := tradeExposure(order)
	if err != nil {
		return err
	}
	gross, err := tf.normalizedSpot(ctx, order, report)
	if err != nil {
		return err
	}
	if order.TradeMode != pretrade.TradeModeHedgelessDoubleCollateral {
		available, overhead := tf.maxTradeBTC, -1.0
		if sameBTC(order.BTCAmount, order.HedgeNotionalBTC) {
			available -= math.Max(0, exposure-order.BTCAmount)
			overhead = math.Max(0, gross-order.BTCAmount)
		}
		instrument := tf.resolveHedgeInstrument(ctx, order.HedgeVenue, order.HedgeInstrument)
		if err := tf.svc.CheckHedgeSize(ctx, order.HedgeVenue, instrument, order.HedgeNotionalBTC, available, overhead); err != nil {
			return err
		}
	}
	if !(exposure <= tf.maxTradeBTC && gross <= tf.maxTradeBTC) {
		return fmt.Errorf("trade needs %.8f BTC including reserves and lot rounding, above the %.8f BTC cap", math.Max(gross, exposure), tf.maxTradeBTC)
	}
	if err := tf.checkSpotSize(ctx, order, gross); err != nil {
		return err
	}
	return tf.previewSpot(ctx, order, gross)
}

// The generic listing shown before the daemon quote does not include Bisq's
// exact funding amount. Only check that amount once the daemon has supplied it.
func OrderForPreview(dex, quoteID string, r *db.ResolvedRoute) Order {
	return Order{
		Dex: strings.ToLower(strings.TrimSpace(dex)), QuoteID: quoteID, ResolvedRoute: r,
		Provider: r.Provider, MarketSide: r.MarketSide, TradeMode: r.TradeMode,
		BTCAmount: r.BTCAmount, FiatCurrency: r.FiatCurrency, FiatAmount: r.FiatAmount,
		RequiredCapital: r.RequiredCapital, RequiredBTCLiquidity: r.RequiredBTCLiquidity, SecurityDepositBTC: r.SecurityDepositBTC,
		HedgeVenue: r.HedgeVenue, HedgeNotionalBTC: r.HedgeNotional, HedgeSide: r.HedgeSide, Leverage: r.Leverage,
		RoutingFeeAllowanceSat: r.RoutingFeeAllowanceSat, CEXWithdrawalFeeBTC: r.CEXWithdrawalFeeBTC, SwapSafetyHeadroomBTC: r.SwapSafetyHeadroomBTC,
	}
}
