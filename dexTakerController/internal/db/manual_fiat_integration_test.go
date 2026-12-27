package db

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
)

func setupManualAccount(t *testing.T, repo *TransactionRepository) json.RawMessage {
	t.Helper()
	if err := repo.db.Exec(`ALTER TABLE accounts ADD COLUMN is_active BOOLEAN NOT NULL DEFAULT TRUE;
 INSERT INTO accounts(id) VALUES (10); INSERT INTO payment_methods VALUES ('SEPA',10,true)`).Error; err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(`{"tradeflow_order":{"fiat_account_id":10}}`)
}

// Uses the same disposable-schema PostgreSQL harness as the Bisq suite
// (BISQ_TEST_DATABASE_URL).
func TestConfirmFiatReceivedManuallyIsConditional(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()
	rows := []Transaction{
		{ID: 1, Direction: "bid", Status: StatusDexPositionTaken},
		{ID: 2, Direction: "bid", Status: StatusCexTradeSuccessful},
		{ID: 3, Direction: "bid", Status: StatusDexFiatHasArrived},
		{ID: 4, Direction: "bid", Status: StatusDexPositionTaken, TransactionComplete: true},
		{ID: 5, Direction: "ask", Status: StatusDexPositionTaken},
	}
	rows[0].DexOfferCreation = setupManualAccount(t, repo)
	rows[0].PaymentMethod = "SEPA"
	for i := range rows {
		if err := database.Omit("Cex", "CexHedgingPosition", "Dex", "BTCPoolRefillStatus").Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := database.Exec("UPDATE payment_methods SET account_id=11").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ConfirmFiatReceivedManually(ctx, 1, ManualFiatEvidence{Operator: "test"}); !errors.Is(err, ErrInvalidFiatEvidence) {
		t.Fatal("manual confirmation accepted a changed account")
	}
	if err := database.Exec("UPDATE payment_methods SET account_id=10").Error; err != nil {
		t.Fatal(err)
	}
	// Concurrent operators (or operator vs fiat-controller): exactly one wins.
	var wg sync.WaitGroup
	results := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.ConfirmFiatReceivedManually(ctx, 1, ManualFiatEvidence{Operator: "kili", Note: "app"})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	won := 0
	for err := range results {
		switch {
		case err == nil:
			won++
		case errors.Is(err, ErrManualFiatAlreadyConfirmed):
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d confirmations advanced the row, want exactly 1", won)
	}
	tx, err := repo.GetTransaction(1)
	if err != nil {
		t.Fatal(err)
	}
	var ev map[string]any
	if err := json.Unmarshal(tx.DexFiatArrival, &ev); err != nil {
		t.Fatalf("evidence %s: %v", tx.DexFiatArrival, err)
	}
	if err := repo.VerifyFiatArrivalEvidence(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if tx.Status != StatusDexFiatHasArrived || ev["source"] != ManualFiatSource || ev["operator"] != "kili" || ev["timestamp"] == nil {
		t.Fatalf("status=%s evidence=%v", tx.Status, ev)
	}

	for id, want := range map[uint]error{
		2:  ErrManualFiatWrongStatus,
		3:  ErrManualFiatAlreadyConfirmed,
		4:  ErrManualFiatWrongStatus,
		5:  ErrManualFiatWrongStatus,
		99: ErrManualFiatNotFound,
	} {
		if _, err := repo.ConfirmFiatReceivedManually(ctx, id, ManualFiatEvidence{Operator: "kili"}); !errors.Is(err, want) {
			t.Errorf("tx %d: err = %v, want %v", id, err, want)
		}
	}
}

func TestPreTradeSettingsRepository(t *testing.T) {
	_, database := bisqPostgres(t)
	ctx := context.Background()
	repo := NewPreTradeSettingsRepository(database)
	if err := database.Exec(`CREATE TABLE transactional_liquidity_settings (id INT PRIMARY KEY DEFAULT 1)`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx); err == nil {
		t.Fatal("Get before the migration succeeded; the policy must fail closed on a missing column")
	}
	if required, _ := repo.PaymentNotificationsRequired(ctx); !required {
		t.Fatal("an unreadable setting must keep notifications required")
	}
	raw, err := os.ReadFile("../../../dexUnifiedApi/db/migrations/20261218140000_require_payment_notifications.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(string(raw)).Error; err != nil {
		t.Fatal(err)
	}
	if got, err := repo.Get(ctx); err != nil || !got.RequirePaymentNotifications {
		t.Fatalf("missing row: Get = %+v, %v; want default true", got, err)
	}
	if got, err := repo.SetRequirePaymentNotifications(ctx, false); err != nil || got.RequirePaymentNotifications {
		t.Fatalf("Set(false) = %+v, %v", got, err)
	}
	if required, err := repo.PaymentNotificationsRequired(ctx); err != nil || required {
		t.Fatalf("PaymentNotificationsRequired = %v, %v; want false", required, err)
	}
	if got, err := repo.SetRequirePaymentNotifications(ctx, true); err != nil || !got.RequirePaymentNotifications {
		t.Fatalf("Set(true) = %+v, %v", got, err)
	}
}
