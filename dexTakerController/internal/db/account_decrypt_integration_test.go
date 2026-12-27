package db

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"commons/credentialcrypto"
)

func TestGetAccountByIDDecryptsContactFieldsAndBeginTradeIgnoresSoftDeleted(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	t.Setenv("APP_ENCRYPTION_KEY", key)

	repo, database := bisqPostgres(t)
	ctx := context.Background()

	if err := database.AutoMigrate(&Account{}); err != nil {
		t.Fatalf("migrate accounts: %v", err)
	}

	encEmail, err := credentialcrypto.Encrypt("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	encPhone, err := credentialcrypto.Encrypt("+49123456789")
	if err != nil {
		t.Fatal(err)
	}
	encTag, err := credentialcrypto.Encrypt("@alice_pay")
	if err != nil {
		t.Fatal(err)
	}

	var accountID int64
	if err := database.WithContext(ctx).Raw(`
		INSERT INTO accounts (provider, category, email, phone, payment_tag)
		VALUES ('Revolut', 'fiat', ?, ?, ?)
		RETURNING id
	`, encEmail, encPhone, encTag).Scan(&accountID).Error; err != nil {
		t.Fatalf("insert encrypted account: %v", err)
	}

	got, err := repo.GetAccountByID(ctx, accountID)
	if err != nil {
		t.Fatalf("GetAccountByID: %v", err)
	}
	if got == nil {
		t.Fatal("GetAccountByID returned nil")
	}
	if got.Email != "alice@example.com" || got.Phone != "+49123456789" || got.PaymentTag != "@alice_pay" {
		t.Fatalf("decrypted fields = (%q, %q, %q), want plaintext values", got.Email, got.Phone, got.PaymentTag)
	}

	// Verify BeginTrade ignores soft-deleted rows (deleted_at IS NOT NULL).
	setupReservationTables(t, repo)
	repo.WithTradeLimits(TradeLimits{Enabled: true, MinProfitMinor: 1, MaxTradeLossCents: 100, MaxDailyLossCents: 200, WorkersEnabled: true, MaxBTC: 0.05, MaxTrades24h: 1})
	tx := Transaction{
		Direction: "bid",
		Status:    StatusCexCryptoWithdrawalArrived,
		Dex:       DexBisq,
		TradeMode: "hedgefull_single_collateral",
		CreatedAt: time.Now(),
	}
	if err := repo.CreateTransaction(&tx); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteTransaction(tx.ID); err != nil {
		t.Fatal(err)
	}
	unlock, err := repo.BeginTrade(ctx, 0.01)
	if err != nil {
		t.Fatalf("BeginTrade blocked by soft-deleted transaction: %v", err)
	}
	unlock()
}
