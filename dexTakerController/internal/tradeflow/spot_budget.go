package tradeflow

import (
	"context"
	"fmt"
	"math"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/pretrade"
)

// bisqQuotedSpotBTC mirrors the exact net requirement in the daemon requote.
// The deposit is refundable. Only a hedgefull buy has to acquire it.
func bisqQuotedSpotBTC(order Order) float64 {
	plan := order.BisqPlan
	sats := plan.TotalToPaySats
	if order.TradeMode == pretrade.TradeModeHedgelessDoubleCollateral {
		sats = plan.TradeAmountSats + plan.TakerFeeSats + plan.MiningFeeSats + plan.MaxFundingFeeSats + max(plan.MiningFeeSats, plan.MaxFundingFeeSats)
	}
	return float64(sats)/1e8 + order.CEXWithdrawalFeeBTC + order.ResolvedRoute.CostInputs.SpotTakerFeeBTC
}

func quotedSpotFeeRate(order Order) float64 {
	basis := order.BTCAmount
	if order.BisqPlan != nil {
		basis = bisqQuotedSpotBTC(order)
	}
	return order.ResolvedRoute.CostInputs.SpotTakerFeeBTC / basis
}

// quotedProfit is the quoted net profit in fiat for the given fiat proceeds.
func quotedProfit(r *db.ResolvedRoute, btc, proceeds float64) float64 {
	ref := r.CostInputs.ReferencePrice
	return math.Min(btc*ref*r.NetPremiumPercent/100, proceeds-(btc+r.TotalCostBTC)*ref)
}

// DefaultBisqCexSpend is the exchange spending limit when the user set none.
// The quoted capital alone would refuse any price at or above the quote, so add
// the spot commission reserve and the price rise that the slippage setting and
// the quoted profit both allow. spotBudget still protects the minimum profit.
func DefaultBisqCexSpend(r *db.ResolvedRoute) float64 {
	rise := r.RequiredCapital * cexaccount.SpotMaxSlippagePct(r.Provider) / 100
	rise = math.Max(0, math.Min(rise, quotedProfit(r, r.BTCAmount, r.FiatAmount)))
	return r.RequiredCapital + r.CostInputs.SpotTakerFeeBTC*r.CostInputs.ReferencePrice + rise
}

// bisqCapitalNeeded is the exchange balance to require before a Bisq trade
// commits anything: the most its buy may cost, not only the quoted cost.
func bisqCapitalNeeded(order Order) float64 {
	if order.ResolvedRoute == nil || order.BisqPlan == nil {
		return order.RequiredCapital
	}
	return math.Max(order.RequiredCapital, math.Min(order.BisqPlan.MaxCexFiatSpend, DefaultBisqCexSpend(order.ResolvedRoute)))
}

func positiveFinite(v float64) bool { return v > 0 && !math.IsInf(v, 0) }

// Price movements affect the entire normalized purchase, even when it
// includes refundable collateral. The quote already charged the spot fee,
// so only incremental costs consume its net profit. Preserve the admitted minimum profit.
func spotBudget(order Order, gross float64) (pretrade.SpotBudget, error) {
	var b pretrade.SpotBudget
	r := order.ResolvedRoute
	if order.BisqPlan == nil && (r == nil || r.SnapshotRevision == 0) {
		// Historical rows have no execution quote. They can be reconciled,
		// but the exchange service never submits an order without a budget.
		return b, nil
	}
	if r == nil || !positiveFinite(gross) || !positiveFinite(order.BTCAmount) ||
		!positiveFinite(r.CostInputs.ReferencePrice) || !positiveFinite(r.NetPremiumPercent) ||
		!(r.TotalCostBTC >= 0) || !positiveFinite(r.FiatAmount) {
		return b, fmt.Errorf("spot buy requires a priced, profitable execution quote")
	}
	ref := r.CostInputs.ReferencePrice
	rate := quotedSpotFeeRate(order)
	if !(rate >= 0 && rate < 0.1) {
		return b, fmt.Errorf("invalid quoted spot fee rate")
	}
	proceeds := r.FiatAmount
	if order.BisqPlan != nil && order.BisqPlan.MinFiatProceeds > 0 {
		proceeds = math.Min(proceeds, order.BisqPlan.MinFiatProceeds)
	}
	profit := quotedProfit(r, order.BTCAmount, proceeds)
	minimum := float64(max(1, order.MinProfitMinor)) / 100
	if !positiveFinite(profit) || profit < minimum {
		return b, fmt.Errorf("net profit is below %.2f after quoted costs", minimum)
	}
	// Reserve commission in case it is collected in the quote asset, even
	// on venues that normally charge it in BTC or a separate fee token.
	maxCost := (gross+r.CostInputs.SpotTakerFeeBTC)*ref + profit - minimum
	if plan := order.BisqPlan; plan != nil {
		if !positiveFinite(plan.MaxCexFiatSpend) || !positiveFinite(r.RequiredCapital) {
			return b, fmt.Errorf("missing Bisq CEX spending limit or quoted capital")
		}
		// The requote includes hedge collateral and opening fees in capital.
		// Never spend that portion on spot, including after lot rounding.
		reserved := math.Max(0, r.RequiredCapital-bisqQuotedSpotBTC(order)*ref)
		maxCost = math.Min(maxCost, plan.MaxCexFiatSpend-reserved)
	}
	price := math.Min(ref+(profit-minimum)/gross, maxCost/(gross*(1+rate)))
	if !positiveFinite(price) || !positiveFinite(maxCost) {
		return b, fmt.Errorf("no remaining spot budget after reserved capital")
	}
	return pretrade.SpotBudget{
		QuantityBTC: gross, MaxPrice: price, MaxDebitFiat: maxCost,
		MaxCommissionBTC: maxSpotCommissionBTC(order, gross),
		MaxNetworkFeeBTC: order.CEXWithdrawalFeeBTC,
	}, nil
}

func validateSpotCost(order Order, spot *cexaccount.SpotOrderResult) error {
	fill := spot.Execution
	b, err := spotBudget(order, fill.FilledBTC)
	if err != nil || b.QuantityBTC == 0 {
		return err
	}
	cost := fill.FilledFiat
	if cost == 0 {
		cost = fill.AverageRate * fill.FilledBTC
	}
	if !positiveFinite(cost) {
		return fmt.Errorf("missing or invalid spot fill cost")
	}
	debit := cost + spot.FeeInCurrency(order.FiatCurrency)
	if cost > b.MaxPrice*fill.FilledBTC+1e-9 || debit > b.MaxDebitFiat+1e-9 {
		return fmt.Errorf("spot debit %.8f %s exceeds approved spend or profitable price limit %.8f", debit, order.FiatCurrency, b.MaxPrice)
	}
	return nil
}

func (tf *TradeFlow) previewSpot(ctx context.Context, order Order, gross float64) error {
	budget, err := spotBudget(order, gross)
	if err != nil {
		return err
	}
	return tf.svc.PreviewSpotBuy(ctx, gross, pretrade.Params{
		Provider: order.Provider, FiatCurrency: order.FiatCurrency, RequiredCapital: order.RequiredCapital,
		QuotedReferencePrice: quotedReferencePrice(order), SpotBudget: budget,
	})
}
