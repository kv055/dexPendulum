package lnd

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
	"google.golang.org/grpc"
)

func TestFindOnChainSendMatchesExactOutput(t *testing.T) {
	client := fakeServer{unary: func(_ context.Context, method string, _ any) (any, error) {
		if method != "GetTransactions" {
			return nil, unexpected(t, method)
		}
		return &lnrpc.TransactionDetails{Transactions: []*lnrpc.Transaction{
			{TxHash: "other", Amount: -500, OutputDetails: []*lnrpc.OutputDetail{{Address: "bc1qother", Amount: 500}}},
			{TxHash: "deadbeef", Amount: -1_000_000, OutputDetails: []*lnrpc.OutputDetail{{Address: "bc1qdeposit", Amount: 1_000_000}}},
		}}, nil
	}}.client(t)

	txid, found, err := client.FindOnChainSend(t.Context(), "bc1qdeposit", 1_000_000)
	if err != nil || !found || txid != "deadbeef" {
		t.Fatalf("FindOnChainSend = (%q, %v, %v), want (deadbeef, true, nil)", txid, found, err)
	}
	if _, found, err := client.FindOnChainSend(t.Context(), "bc1qdeposit", 999_999); err != nil || found {
		t.Fatalf("wrong amount matched: found=%v err=%v", found, err)
	}
	if _, found, err := client.FindOnChainSend(t.Context(), "bc1qmissing", 1_000_000); err != nil || found {
		t.Fatalf("missing address matched: found=%v err=%v", found, err)
	}
	if _, _, err := client.FindOnChainSend(t.Context(), "", 1_000_000); err == nil {
		t.Fatal("empty address should fail validation")
	}
}

func TestLookupLightningPaymentNormalizesHashEncoding(t *testing.T) {
	hexAB, hexCD := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	fake := routerFake{track: func(hash string, stream grpc.ServerStream) error {
		switch hash {
		case hexAB:
			return holdOpen(stream, hash, lnrpc.Payment_SUCCEEDED)
		case hexCD:
			return holdOpen(stream, hash, lnrpc.Payment_FAILED)
		}
		return paymentNotFound(hash, stream)
	}}
	client := fake.client(t)
	rawCD, _ := hex.DecodeString(hexCD)
	for _, tc := range []struct{ name, hash, want string }{
		{"hex", hexAB, "SUCCEEDED"},
		{"base64", base64.StdEncoding.EncodeToString(rawCD), "FAILED"},
		{"url base64", base64.URLEncoding.EncodeToString(rawCD), "FAILED"},
		{"missing", strings.Repeat("ef", 32), ""},
	} {
		status, found, err := client.LookupLightningPayment(t.Context(), tc.hash)
		if err != nil || status != tc.want || found != (tc.want != "") {
			t.Errorf("%s lookup = (%q, %v, %v), want %q", tc.name, status, found, err, tc.want)
		}
	}
	if _, _, err := client.LookupLightningPayment(t.Context(), "not-a-hash"); err == nil {
		t.Fatal("invalid hash should fail validation")
	}
}

func TestRelayNeedsUniqueLabeledExternalOutput(t *testing.T) {
	const label = "dexrelay-test"
	for _, tc := range []struct {
		name                          string
		net, output                   int64
		ref                           string
		ours, conflicted, twice, want bool
	}{
		{name: "correct", net: -10500, output: 10000, ref: label, want: true},
		{name: "wallet debit includes other outputs and fees", net: -10000, output: 3000, ref: label},
		{name: "no output details", net: -10000, ref: label},
		{name: "incoming", net: 10000, output: 10000, ref: label},
		{name: "change", net: -11000, output: 10000, ref: label, ours: true},
		{name: "unrelated previous payment", net: -10500, output: 10000, ref: "other"},
		{name: "conflicted transaction", net: -10500, output: 10000, ref: label, conflicted: true},
		{name: "duplicate", net: -10500, output: 10000, ref: label, twice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
				if r, ok := req.(*lnrpc.SendCoinsRequest); ok {
					if r.Label != label || r.Addr != "bc1qdeposit" || r.Amount != 10000 || r.SatPerVbyte != 2 || r.SendAll || r.SpendUnconfirmed {
						t.Errorf("send request = %v", r)
					}
					return &lnrpc.SendCoinsResponse{Txid: "new"}, nil
				}
				tx := &lnrpc.Transaction{TxHash: "new", Amount: tc.net, Label: tc.ref}
				if tc.conflicted {
					tx.NumConfirmations = -1
				}
				if tc.output != 0 {
					tx.OutputDetails = []*lnrpc.OutputDetail{{Address: "bc1qdeposit", Amount: tc.output, IsOurAddress: tc.ours}, {OutputIndex: 1, Address: "bc1qother", Amount: 6500}}
				}
				txs := []*lnrpc.Transaction{tx}
				if tc.twice {
					txs = append(txs, tx)
				}
				return &lnrpc.TransactionDetails{Transactions: txs}, nil
			}}.client(t)
			if tc.want {
				if id, err := client.SendOnChainWithLabel(t.Context(), "bc1qdeposit", 10000, 2, label); err != nil || id != "new" {
					t.Fatal(id, err)
				}
			}
			id, found, err := client.FindLabeledSend(t.Context(), "bc1qdeposit", 10000, label)
			if found != tc.want || (found && id != "new") || (err != nil) != tc.twice {
				t.Fatalf("id=%q found=%v err=%v", id, found, err)
			}
		})
	}
}
