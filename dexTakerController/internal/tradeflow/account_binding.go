package tradeflow

import (
	"context"
	"errors"
	"fmt"

	"dexTakerController/internal/cexaccount"
)

type fiatResolver interface {
	ActiveFiatAccount(context.Context, string) (int64, error)
}
type spotBinder interface {
	BindSpot(context.Context, string, float64) (*cexaccount.SpotBinding, error)
}

func (tf *TradeFlow) pinFiatAccount(ctx context.Context, o *Order) error {
	r, ok := tf.store.(fiatResolver)
	if !ok {
		return nil
	}
	id, err := r.ActiveFiatAccount(ctx, o.PaymentMethod)
	if err != nil {
		return err
	}
	if o.BisqPlan != nil && o.BisqPlan.LocalAccountID != id || o.FiatAccountID != 0 && o.FiatAccountID != id || o.TransactionID != 0 && o.FiatAccountID == 0 && o.BisqPlan == nil {
		return errors.New("receiving account changed or missing from admitted trade")
	}
	o.FiatAccountID = id
	return nil
}

func (tf *TradeFlow) bindSpot(ctx context.Context, o *Order) (context.Context, error) {
	o.MinProfitMinor = max(o.MinProfitMinor, tf.minProfitMinor)
	b, ok := tf.svc.(spotBinder)
	if !ok {
		return ctx, nil
	}
	if _, durable := tf.store.(fiatResolver); durable && o.TransactionID != 0 && o.SpotBinding == nil {
		return ctx, errors.New("admitted trade has no spot credential binding")
	}
	ctx = cexaccount.WithSpotBinding(ctx, o.SpotBinding)
	binding, err := b.BindSpot(ctx, o.Provider, o.CEXWithdrawalFeeBTC)
	if err != nil {
		return ctx, fmt.Errorf("bind trade credentials: %w", err)
	}
	if o.SpotBinding != nil && *binding != *o.SpotBinding {
		return ctx, errors.New("admitted withdrawal budget or credentials changed")
	}
	o.SpotBinding = binding
	return cexaccount.WithSpotBinding(ctx, binding), nil
}

// BindBisqOrder runs before the quote is durably accepted.
func (tf *TradeFlow) BindBisqOrder(ctx context.Context, o *Order) error {
	if err := tf.pinFiatAccount(ctx, o); err != nil {
		return err
	}
	_, err := tf.bindSpot(ctx, o)
	return err
}
