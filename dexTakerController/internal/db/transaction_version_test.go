package db

import (
	"context"
	"errors"
	"testing"
)

func TestStaleChatCannotUndoFiatConfirmation(t *testing.T) {
	repo, _ := bisqPostgres(t)
	tx := &Transaction{Direction: "bid", Status: StatusDexPositionTaken, Dex: DexRoboSats, TradeMode: "hedgefull_single_collateral", Cex: CexBinance, FiatAmount: 50, FiatCurrency: "EUR", HubAddress: "test"}
	tx.DexOfferCreation = setupManualAccount(t, repo)
	tx.PaymentMethod = "SEPA"
	if e := repo.CreateTransaction(tx); e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	e := WithLockedTrade(ctx, repo, tx, func(snapshot *Transaction) error {
		_, e := repo.ConfirmFiatReceivedManually(ctx, tx.ID, ManualFiatEvidence{Operator: "test"})
		if e != nil {
			return e
		}
		snapshot.CounterpartyPaymentInfo = []byte("{}")
		return repo.UpdateTransaction(snapshot)
	})
	if !errors.Is(e, ErrStaleTransaction) {
		t.Fatalf("expected a stale write conflict, got %v", e)
	}
	latest, e := repo.GetTransaction(tx.ID)
	if e != nil {
		t.Fatal(e)
	}
	if latest.Status != StatusDexFiatHasArrived || len(latest.DexFiatArrival) == 0 {
		t.Fatal("lost confirmed fiat status or evidence")
	}
}

func TestTransactionVersionRejectsStaleReceiptAndMissingRows(t *testing.T) {
	repo, _ := bisqPostgres(t)
	tx := &Transaction{Direction: "bid", Status: StatusDexPositionTaken, Dex: DexRoboSats, TradeMode: "hedgefull_single_collateral", Cex: CexBinance, FiatAmount: 50, FiatCurrency: "EUR", HubAddress: "test"}
	if err := repo.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	stale := *tx
	for _, value := range []string{"first", "second"} {
		tx.DexOfferID = value
		if err := repo.UpdateTransaction(tx); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.UpdateTransaction(&stale); !errors.Is(err, ErrStaleTransaction) {
		t.Fatalf("stale receipt: %v", err)
	}
	if err := repo.DeleteTransaction(tx.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateTransaction(tx); !errors.Is(err, ErrStaleTransaction) {
		t.Fatalf("deleted row: %v", err)
	}
}
