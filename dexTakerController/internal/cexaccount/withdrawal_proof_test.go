package cexaccount

import (
	"context"
	"dexTakerController/internal/bitcoin"
	"testing"
)

type chainProof struct {
	proof bitcoin.FundingProof
	err   error
}

func (c chainProof) ProveFunding(context.Context, string, string, uint64, int64) (*bitcoin.FundingProof, error) {
	return &c.proof, c.err
}
func TestWithdrawalProof(t *testing.T) {
	receipt := WithdrawalStatus{Provider: "binance", WithdrawalID: "wd", CexStatus: "completed", TxHash: "hash", Address: "addr", AmountBTC: "0.01", FeeBTC: .0001}
	output := bitcoin.FundingProof{TxID: "hash", Address: "addr", AmountSats: 990000, Confirmations: 1}
	for _, name := range []string{"exact", "no fee evidence", "wrong provider", "wrong id", "wrong tx", "wrong output", "wrong amount", "unconfirmed", "too much", "pending", "conflicting history", "invalid fee", "coinbase net"} {
		t.Run(name, func(t *testing.T) {
			status, source, provider := receipt, chainProof{proof: output}, "binance"
			switch name {
			case "no fee evidence":
				status.FeeBTC = 0
			case "wrong provider":
				status.Provider = "kraken"
			case "wrong id":
				status.WithdrawalID = "other"
			case "wrong tx":
				source.proof.TxID = "other"
			case "wrong output":
				source.proof.Address = "other"
			case "wrong amount":
				source.proof.AmountSats--
			case "too much":
				source.proof.AmountSats++
			case "unconfirmed":
				source.err = bitcoin.ErrFundingUnconfirmed
			case "pending":
				status.CexStatus = "processing"
			case "conflicting history":
				status.AmountBTC = "0.011"
			case "invalid fee":
				status.FeeBTC = -1
			case "coinbase net":
				provider = "coinbase"
				status.Provider = provider
				source.proof.AmountSats = 1000000
			}
			proof, err := VerifyWithdrawal(context.Background(), source, &status, provider, "wd", "hash", "addr", .01)
			if (proof != nil) != (name == "exact" || name == "coinbase net") {
				t.Fatalf("proof=%v err=%v", proof, err)
			}
		})
	}
}
func TestInvalidExposureCapsFailClosed(t *testing.T) {
	for _, invalid := range []string{"-1", "0", "NaN", "Inf", "oops"} {
		t.Setenv("MAX_MARKET_BUY_BTC", invalid)
		t.Setenv("MAX_HEDGE_BTC", invalid)
		if maxMarketBuyBTC() != 0 || maxHedgeBTC() != 0 {
			t.Fatalf("accepted %q", invalid)
		}
	}
}
