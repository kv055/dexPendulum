package dexrelay

import (
	"context"
	"errors"
	"testing"

	"dexTakerController/internal/db"
)

func TestTakeSurvivesLostReceipt(t *testing.T) {
	for _, failure := range []int{1, 2} {
		var events []string
		store := &scriptStore{fail: map[int]error{failure: errors.New("db unavailable")}}
		lnd := &fakeLND{}
		worker := func() *Worker {
			return &Worker{repo: store, taker: fakeTaker{events: &events, deposit: "escrow"}, lnd: lnd, satPerVb: 2, liquidity: fakeLiquidity{}}
		}
		tx := &db.Transaction{ID: 1, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexHodlHodl, CexBitcoinAmount: .01, DexOfferCreation: metaFor("hodlhodl")}
		if err := worker().relayToDEX(context.Background(), tx); err == nil {
			t.Fatal("expected write error")
		}
		if failure == 2 {
			resumed := resumeRow(t, store, tx)
			if err := worker().relayToDEX(context.Background(), resumed); err == nil || resumed.Status != db.StatusDexTakenFundingNeedsReview {
				t.Fatalf("resume = %s, %v", resumed.Status, err)
			}
		}
		if len(events) != failure-1 || lnd.sendCalls != 0 {
			t.Fatalf("failed write %d: calls %v, sends %d", failure, events, lnd.sendCalls)
		}
	}
}

func TestRelayDoesNotSpendWithdrawalReserve(t *testing.T) {
	meta, err := db.ParseDexOfferCreation(metaFor("hodlhodl"))
	if err != nil {
		t.Fatal(err)
	}
	meta.ResolvedRoute.RequiredBTCLiquidity = 0
	amount, _ := relayLightningBudget(&db.Transaction{CexBitcoinAmount: .0101}, meta)
	if amount != 1000000 {
		t.Fatalf("relay increased approved amount to %d sats", amount)
	}
}
