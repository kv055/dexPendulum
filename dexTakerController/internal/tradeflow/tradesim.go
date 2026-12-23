//go:build tradesim

package tradeflow

import "context"

func (tf *TradeFlow) SimulationRefillTick(ctx context.Context) { tf.runRefillOnce(ctx) }
