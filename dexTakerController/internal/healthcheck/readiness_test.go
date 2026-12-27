package healthcheck

import (
	"testing"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

func TestReadinessBisqWrongTrade(t *testing.T) {
	for _, tc := range []struct {
		name, trade, deposit string
		inputs               []string
	}{
		{"other trade", "other", "deposit-1", []string{"deposit-1"}},
		{"other deposit", "trade-1", "other", []string{"other"}},
		{"unrelated payout", "trade-1", "deposit-1", []string{"other"}},
		{"unknown inputs", "trade-1", "deposit-1", nil},
		{"mixed inputs", "trade-1", "deposit-1", []string{"other", "deposit-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := bisqReleasedTransaction(t, "payout")
			h := &HealthChecker{repo: &fakeTransactionStore{},
				bisq: &fakeBisqPositionSource{trade: &bisq.Trade{TradeID: tc.trade, DepositTxID: tc.deposit, IsPayoutPublished: true, PayoutTxID: "payout"}},
				btc:  &fakeBitcoinTransactionSource{status: &bitcoin.TxStatus{TxID: "payout", InputTxIDs: tc.inputs, Confirmed: true, Confirmations: 3}}}
			if err := h.verifyDexPositionReleased(t.Context(), tx); err == nil || tx.TransactionComplete {
				t.Fatalf("unrelated payout accepted: %v", err)
			}
		})
	}
}

func TestReadinessRoboWrongTrade(t *testing.T) {
	for name, pos := range map[string]robosats.Position{
		"different order":   {ID: "987", IsSeller: true, IsTaker: true},
		"wrong participant": {ID: "4242", IsBuyer: true, IsTaker: true},
		"conflicting roles": {ID: "4242", IsSeller: true, IsTaker: true, IsMaker: true},
	} {
		t.Run(name, func(t *testing.T) {
			tx := roboSatsReleasedTransaction(t)
			pos.Status = robosats.StatusSuccessfulTrade
			h := &HealthChecker{repo: &fakeTransactionStore{}, robosats: &fakeRoboSatsOrders{pos: &pos}}
			if err := h.verifyDexPositionReleased(t.Context(), tx); err == nil || tx.TransactionComplete {
				t.Fatalf("unrelated order accepted: %v", err)
			}
		})
	}
}
