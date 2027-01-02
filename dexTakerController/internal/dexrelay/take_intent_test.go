package dexrelay

import (
	"context"
	"errors"
	"testing"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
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

type waitingTaker struct {
	fakeTaker
	err *error
}

func (w waitingTaker) Take(ctx context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error) {
	result, err := w.fakeTaker.Take(ctx, in)
	result.Execution["contract_id"], result.DepositAddress = "c1", ""
	return result, err
}

func (w waitingTaker) ResolveDeposit(ctx context.Context, exchange string, execution map[string]any) (string, string, error) {
	if *w.err != nil {
		return "", "", *w.err
	}
	return w.fakeTaker.ResolveDeposit(ctx, exchange, execution)
}

// A hedged HodlHodl sale keeps its saved contract while the buyer has not
// confirmed, never takes the offer twice, and is parked once the venue gives up.
func TestRelayWaitsForTheBuyer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		end    error
		status db.TransactionStatus
		sends  int
	}{
		{"buyer confirms", nil, db.StatusDexPositionTaken, 1},
		{"buyer never confirms", errors.New("contract c1 was not ready"), db.StatusDexTakenFundingNeedsReview, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			resolve := dexaccount.ErrDepositPending
			store, lnd := &scriptStore{}, &fakeLND{}
			w := &Worker{repo: store, taker: waitingTaker{fakeTaker{events: &events, deposit: "bc1qescrow"}, &resolve}, lnd: lnd, satPerVb: 2, liquidity: fakeLiquidity{}}
			tx := &db.Transaction{ID: 1, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexHodlHodl, CexBitcoinAmount: .01, DexOfferCreation: metaFor("hodlhodl")}
			for range 3 {
				if err := w.relayToDEX(t.Context(), tx); !errors.Is(err, dexaccount.ErrDepositPending) || tx.Status != db.StatusCexCryptoWithdrawalArrived {
					t.Fatalf("waiting: status=%s err=%v", tx.Status, err)
				}
				tx = resumeRow(t, store, tx)
				if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err != nil || meta.ContractID() != "c1" || meta.TakeIntent != nil {
					t.Fatalf("contract not saved: %+v (%v)", meta, err)
				}
			}
			resolve = tc.end
			if err := w.relayToDEX(t.Context(), tx); (err == nil) != (tc.end == nil) || tx.Status != tc.status {
				t.Fatalf("end: status=%s err=%v", tx.Status, err)
			}
			takes := 0
			for _, event := range events {
				if event == "take" {
					takes++
				}
			}
			if takes != 1 || lnd.sendCalls != tc.sends {
				t.Fatalf("takes=%d sends=%d", takes, lnd.sendCalls)
			}
		})
	}
}
