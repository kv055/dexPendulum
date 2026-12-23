//go:build tradesim

package tradecost

import (
	"commons/tradecost/cextrading"
	"commons/tradesim"
)

// NewSimulationEstimator includes an executable position, unlike cost-only test estimates.
func NewSimulationEstimator() *TradeCostEstimator {
	e := NewFixedEstimatorForTesting("kraken", "hodlhodl", tradesim.SpotBPS/1e4, tradesim.WithdrawalSat/1e8, tradesim.DexBPS/1e4, tradesim.NetworkSat/1e8)
	e.cexCostOverride = fixedCexCost("kraken", tradesim.SpotBPS/1e4, tradesim.WithdrawalSat/1e8, func(in cextrading.Input) cextrading.HedgeBreakdown {
		notional := in.BTCAmount * in.RefPriceEUR
		return cextrading.HedgeBreakdown{
			Venue: "coinbase_futures", Instrument: "BTC-PERP", Side: "short",
			OpenFeeBTC: 0.000008, CloseFeeBTC: 0.000010, FeeSumBTC: 0.000018, FeeSumPct: 0.18,
			Position: &HedgePositionDetail{
				Side: "short", HedgeRatio: 1, LeverageUsed: 5, HedgeNotionalEUR: notional,
				InitialMarginEUR: notional / 5, RecommendedCollateral: notional / 5, BTCPrice: in.RefPriceEUR,
			},
		}
	})
	return e
}
