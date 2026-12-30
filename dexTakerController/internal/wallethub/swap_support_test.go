package lnd

import (
	"context"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
)

func invoiceClient(t *testing.T, check func(*lnrpc.Invoice)) *Client {
	return fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
		invoice, ok := req.(*lnrpc.Invoice)
		if !ok {
			return nil, unexpected(t, method)
		}
		check(invoice)
		return &lnrpc.AddInvoiceResponse{PaymentRequest: "lnbc1", RHash: []byte{1, 2}}, nil
	}}.client(t)
}

func TestCreateRoutableInvoiceRequestsRouteHints(t *testing.T) {
	c := invoiceClient(t, func(req *lnrpc.Invoice) {
		if !req.Private || req.ValueMsat != 50_000_000 || req.Expiry != 3600 || req.Memo != "swap" {
			t.Errorf("invoice request = %v; want private route hints", req)
		}
	})
	resp, err := c.CreateRoutableInvoice(t.Context(), 50_000_000, "swap", 0)
	if err != nil || resp.PaymentRequest != "lnbc1" || string(resp.RHash) != "\x01\x02" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestCreateInvoiceStaysPublicByDefault(t *testing.T) {
	c := invoiceClient(t, func(req *lnrpc.Invoice) {
		if req.Private || req.Expiry != 60 {
			t.Errorf("plain invoices must not change behaviour: %v", req)
		}
	})
	if _, err := c.CreateInvoice(t.Context(), 1000, "x", 60); err != nil {
		t.Fatal(err)
	}
}

func TestEstimateFeeRateConvertsAndRoundsUp(t *testing.T) {
	for _, tc := range []struct {
		perKw, want int64
	}{
		{253, 2},   // LND relay floor 1.012 sat/vB -> 2
		{2500, 10}, // exact
		{2501, 11}, // rounds up
		{0, 0},     // invalid
		{-1, 0},    // invalid
	} {
		c := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
			if r, ok := req.(*walletrpc.EstimateFeeRequest); !ok || r.ConfTarget != 2 {
				return nil, unexpected(t, method)
			}
			return &walletrpc.EstimateFeeResponse{SatPerKw: tc.perKw}, nil
		}}.client(t)
		got, err := c.EstimateFeeRate(t.Context(), 2)
		if got != tc.want || (err != nil) != (tc.want == 0) {
			t.Fatalf("%d sat/kw: got %d err %v; want %d", tc.perKw, got, err, tc.want)
		}
	}
}
