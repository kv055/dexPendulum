package tradeflow

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
)

// waitingDEX answers that the contract is not ready yet until the given lookup.
type waitingDEX struct {
	fakeHedgelessDEX
	store   *fakeStore
	readyAt int
	giveUp  error
	onWait  func()
	lookups []time.Time
	saved   string
}

func (d *waitingDEX) ResolveDeposit(_ context.Context, _ string, execution map[string]any) (string, string, error) {
	if len(d.lookups) == 0 {
		// The contract must be saved before anybody confirms it.
		for _, row := range d.store.rows {
			if meta, err := db.ParseDexOfferCreation(row.DexOfferCreation); err == nil {
				d.saved = meta.ContractID()
			}
		}
	}
	d.lookups = append(d.lookups, time.Now())
	if len(d.lookups) < d.readyAt {
		if d.onWait != nil {
			d.onWait()
		}
		return "", "", dexaccount.ErrDepositPending
	}
	if d.giveUp != nil {
		return "", "", d.giveUp
	}
	execution["escrow_address"] = "bc1qescrow"
	return "bc1qescrow", "", nil
}

func TestHedgelessWaitsForTheBuyer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		giveUp error
		parked bool // somebody else parked the trade during the wait
		sends  int
		status db.TransactionStatus
	}{
		{"buyer confirms after 10 minutes", nil, false, 1, db.StatusDexPositionTaken},
		{"buyer never confirms", errors.New("contract c1 was not ready"), false, 0, db.StatusDexTakenFundingNeedsReview},
		{"trade moved on", nil, true, 0, db.StatusDexTakenFundingNeedsReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := newFakeStore()
				dex := &waitingDEX{store: store, readyAt: 11, giveUp: tc.giveUp, fakeHedgelessDEX: fakeHedgelessDEX{
					result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "c1", "exchange": "hodlhodl"}},
				}}
				if tc.parked {
					dex.onWait = func() {
						_ = markDexTakenFundingNeedsReview(store, store.only(t).ID, "parked elsewhere")
					}
				}
				wallet := &fakeHedgelessWallet{}
				order := hedgelessOrder("hodlhodl")
				order.SecurityDepositBTC, order.RequiredBTCLiquidity = 0, order.BTCAmount
				_, err := New(hedgelessService(), store).WithHedgelessExecution(dex, wallet).Run(t.Context(), order)

				row := store.only(t)
				if (err == nil) != (tc.sends == 1) || wallet.sendCalls != tc.sends || row.Status != tc.status {
					t.Fatalf("err=%v sends=%d status=%s", err, wallet.sendCalls, row.Status)
				}
				if dex.takeCalls != 1 || dex.saved != "c1" {
					t.Fatalf("takes=%d, contract saved before the first lookup=%q", dex.takeCalls, dex.saved)
				}
				for i := 1; i < len(dex.lookups); i++ {
					if gap := dex.lookups[i].Sub(dex.lookups[i-1]); gap < time.Minute {
						t.Fatalf("lookup %d came after %s", i, gap)
					}
				}
				if tc.sends == 1 {
					meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
					if err != nil || meta.Execution["escrow_address"] != "bc1qescrow" || wallet.lastAddress != "bc1qescrow" {
						t.Fatalf("funded %q, saved %v (%v)", wallet.lastAddress, meta.Execution["escrow_address"], err)
					}
				}
			})
		})
	}
}
