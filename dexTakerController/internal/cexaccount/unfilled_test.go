package cexaccount

import (
	"errors"
	"testing"
)

func TestUnfilledNeedsProofThatNothingWasBought(t *testing.T) {
	receipt := func(change func(*SpotOrderResult)) *SpotOrderResult {
		r := &SpotOrderResult{Provider: "kraken", OrderID: "O-1", Status: "submitted", Execution: &ExecutionDetail{OrderStatus: "canceled"}}
		change(r)
		return r
	}
	for name, tc := range map[string]struct {
		receipt *SpotOrderResult
		empty   bool
	}{
		"canceled":        {receipt(func(*SpotOrderResult) {}), true},
		"expired":         {receipt(func(r *SpotOrderResult) { r.Execution.OrderStatus = "expired" }), true},
		"zero fee line":   {receipt(func(r *SpotOrderResult) { r.Execution.Fees = []FeeLine{{Asset: "EUR"}} }), true},
		"nil":             {nil, false},
		"no order id":     {receipt(func(r *SpotOrderResult) { r.OrderID = " " }), false},
		"no execution":    {receipt(func(r *SpotOrderResult) { r.Execution = nil }), false},
		"incomplete poll": {receipt(func(r *SpotOrderResult) { r.Execution.PollIncomplete = true }), false},
		"filled":          {receipt(func(r *SpotOrderResult) { r.Execution.OrderStatus = "filled" }), false},
		"open":            {receipt(func(r *SpotOrderResult) { r.Execution.OrderStatus = "open" }), false},
		"unknown":         {receipt(func(r *SpotOrderResult) { r.Execution.OrderStatus = "unknown" }), false},
		"no status":       {receipt(func(r *SpotOrderResult) { r.Execution.OrderStatus = "" }), false},
		"partial fill":    {receipt(func(r *SpotOrderResult) { r.Execution.FilledBTC = 0.0001 }), false},
		"cost only":       {receipt(func(r *SpotOrderResult) { r.Execution.FilledFiat = 5 }), false},
		"price only":      {receipt(func(r *SpotOrderResult) { r.Execution.AverageRate = 50000 }), false},
		"fee only":        {receipt(func(r *SpotOrderResult) { r.Execution.Fees = []FeeLine{{Asset: "EUR", Amount: 0.01}} }), false},
	} {
		err := tc.receipt.Unfilled()
		if (err != nil) != tc.empty || tc.empty && (!errors.Is(err, ErrSpotNotFilled) || !errors.Is(err, ErrNothingBought) || errors.Is(err, ErrSpotNotSubmitted)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if !errors.Is(ErrSpotNotSubmitted, ErrNothingBought) || errors.Is(ErrSpotNotSubmitted, ErrSpotNotFilled) {
		t.Error("an unsent order must count as nothing bought")
	}
}
