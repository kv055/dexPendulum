package tradeflow

import (
	"context"
	"fmt"
	"math"
)

type TradeGate interface {
	BeginTrade(context.Context, float64) (func(), error)
}

// BeginTrade holds the repository's admission lock until the execution has
// recorded its outcome. Existing RoboSats jobs already hold the worker lock.
func BeginTrade(ctx context.Context, gate TradeGate, order Order) (func(), error) {
	if gate == nil || order.TransactionID != 0 {
		return func() {}, nil
	}
	size, err := tradeExposure(order)
	if err != nil {
		return nil, err
	}
	return gate.BeginTrade(ctx, size)
}

func tradeExposure(order Order) (float64, error) {
	size := order.BTCAmount
	for _, v := range []float64{order.BTCAmount, order.RequiredBTCLiquidity, order.SecurityDepositBTC, order.HedgeNotionalBTC, order.CEXWithdrawalFeeBTC, order.SwapSafetyHeadroomBTC} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("invalid trade exposure")
		}
	}
	size = math.Max(size+order.SecurityDepositBTC, order.RequiredBTCLiquidity)
	if order.BisqPlan != nil {
		size = math.Max(size, float64(max(order.BisqPlan.TotalToPaySats, order.BisqPlan.MaxWalletDebitSats))/1e8)
	}
	if order.ResolvedRoute != nil && order.ResolvedRoute.UsesLightning() {
		if routingFeeLimit(order) < 0 {
			return 0, fmt.Errorf("invalid routing fee limit")
		}
		size += float64(routingFeeLimit(order)) / 1e8
	}
	size += order.CEXWithdrawalFeeBTC + order.SwapSafetyHeadroomBTC
	return math.Max(size, order.HedgeNotionalBTC), nil
}
