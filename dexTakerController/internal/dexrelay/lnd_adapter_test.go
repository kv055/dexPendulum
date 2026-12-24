package dexrelay

import (
	"context"
	"errors"
	"testing"
)

func TestLNDAdapterNilClientReturnsErrors(t *testing.T) {
	var adapter LNDAdapter
	ctx := context.Background()

	if _, err := adapter.SendOnChain(ctx, "bc1qtest", 1000, 5); err == nil {
		t.Fatal("SendOnChain with nil client should fail")
	}
	if _, err := adapter.PayInvoice(ctx, "lnbc1test", 10); err == nil {
		t.Fatal("PayInvoice with nil client should fail")
	}
	if _, err := adapter.DecodeInvoice(ctx, "lnbc1test"); err == nil {
		t.Fatal("DecodeInvoice with nil client should fail (and not panic)")
	}
	if _, err := adapter.ConfirmedBalanceForAddress(ctx, "bc1qtest"); err == nil {
		t.Fatal("ConfirmedBalanceForAddress with nil client should fail")
	}
	if _, err := adapter.EstimateFeeRate(ctx, 2); err == nil {
		t.Fatal("EstimateFeeRate with nil client should fail")
	}
}

type fakeFeeEstimatingLND struct {
	rate int64
	err  error
}

func (f fakeFeeEstimatingLND) SendOnChain(context.Context, string, int64, int64) (string, error) {
	return "", nil
}
func (f fakeFeeEstimatingLND) PayInvoice(context.Context, string, int64) (string, error) {
	return "", nil
}
func (f fakeFeeEstimatingLND) ConfirmedBalanceForAddress(context.Context, string) (int64, error) {
	return 0, nil
}
func (f fakeFeeEstimatingLND) EstimateFeeRate(context.Context, int) (int64, error) {
	return f.rate, f.err
}

func TestResolveOnChainFeeRateUsesDynamicEstimatorAndSafetyCap(t *testing.T) {
	w := &Worker{satPerVb: 2}

	w.lnd = fakeFeeEstimatingLND{rate: 18}
	got, err := w.resolveOnChainFeeRate(context.Background())
	if err != nil || got != 18 {
		t.Fatalf("got (%d, %v), want (18, nil)", got, err)
	}

	// Fails closed on estimator error rather than falling back to hardcoded 2 sat/vB.
	w.lnd = fakeFeeEstimatingLND{err: errors.New("estimator offline")}
	if _, err := w.resolveOnChainFeeRate(context.Background()); err == nil {
		t.Fatal("expected error when fee estimator fails")
	}

	// Fails closed above 500 sat/vB safety cap.
	w.lnd = fakeFeeEstimatingLND{rate: 750}
	if _, err := w.resolveOnChainFeeRate(context.Background()); err == nil {
		t.Fatal("expected error when estimated fee exceeds safety cap")
	}
}
