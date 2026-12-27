package db

import (
	"os"
	"testing"
	"time"

	"dexTakerController/internal/swap"
	"dexTakerController/internal/testdb"
)

func TestOneFundingClaimPerReservationPostgres(t *testing.T) {
	database := testdb.Open(t)
	for _, path := range []string{"schema/30_submarine_swaps.sql", "migrations/20261227100800_unique_swap_funding.sql"} {
		script, err := os.ReadFile("../../../dexUnifiedApi/db/" + path)
		if err != nil {
			t.Fatal(err)
		}
		if err = database.Exec(string(script)).Error; err != nil {
			t.Fatal(err)
		}
	}
	r := NewSubmarineSwapRepository(database)
	ctx := t.Context()
	reserve := func() error {
		return r.Reserve(ctx, "trade-1", 1, 2000, 1000, 1030, 2000, 2000, 5000, time.Now().Add(time.Minute))
	}
	if err := reserve(); err != nil {
		t.Fatal(err)
	}
	if err := reserve(); err == nil {
		t.Fatal("second creator reused a funding reservation")
	}
	for _, id := range []string{"first", "second"} {
		if err := r.Create(ctx, swap.Record{ID: id, ReservationID: "trade-1", TradeID: 1, State: swap.StatePrepared, LightningOutputSat: 1000, LockupAmountSat: 1030}, []byte("sealed")); err != nil {
			t.Fatal(err)
		}
	}
	// Both workers obtained quotes before either attempted a wallet send.
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{"first", "second"} {
		go func() { <-start; results <- r.MarkFundingPending(ctx, id, "lockup-"+id) }()
	}
	close(start)
	a, b := <-results, <-results
	if (a == nil) == (b == nil) {
		t.Fatalf("expected exactly one successful funding claim: %v, %v", a, b)
	}
	var winner SubmarineSwap
	if err := database.Where("state=?", swap.StateFundingPending).First(&winner).Error; err != nil {
		t.Fatal(err)
	}
	if err := r.MarkFundingPending(ctx, winner.ID, "other"); err == nil {
		t.Fatal("replayed the same funding claim")
	}
	if winner.LockupTxID != "lockup-"+winner.ID {
		t.Fatal("missing transaction identity at funding claim")
	}
	if err := r.MarkFunded(ctx, winner.ID, "other"); err == nil {
		t.Fatal("accepted a different transaction")
	}
	if err := r.MarkFunded(ctx, winner.ID, winner.LockupTxID); err != nil {
		t.Fatal(err)
	}
	if err := r.SetState(ctx, winner.ID, swap.StateSettled); err != nil {
		t.Fatal(err)
	}
	if err := database.Exec("UPDATE submarine_swaps SET state='funding_pending' WHERE state='prepared'").Error; err == nil {
		t.Fatal("database allowed a second funding intent after settlement")
	}
}
