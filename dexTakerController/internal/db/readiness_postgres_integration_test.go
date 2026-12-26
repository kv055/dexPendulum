package db

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestAPIKeyPermissionCheckPreservesKeyOrderPostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()

	if err := database.Exec(`
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT '';
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS is_active BOOLEAN NOT NULL DEFAULT TRUE;
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP;
		CREATE TABLE IF NOT EXISTS api_keys (
			id BIGSERIAL PRIMARY KEY,
			account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			api_key TEXT NOT NULL,
			api_secret TEXT,
			passphrase TEXT,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			permissions JSONB,
			permissions_checked_at TIMESTAMPTZ,
			permission_check_error TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`).Error; err != nil {
		t.Fatalf("create tables: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Exec(`DELETE FROM api_keys; DELETE FROM accounts`)
	})

	var acctID uint
	if err := database.Raw(`INSERT INTO accounts (provider) VALUES ('Binance') RETURNING id`).Scan(&acctID).Error; err != nil {
		t.Fatalf("insert account: %v", err)
	}
	older := time.Now().UTC().Add(-2 * time.Hour)
	newer := time.Now().UTC().Add(-1 * time.Hour)
	var keyOldID, keyNewID uint
	if err := database.Raw(`
		INSERT INTO api_keys (account_id, name, api_key, api_secret, is_active, created_at, updated_at)
		VALUES (?, 'older', 'k-old', 's-old', TRUE, ?, ?) RETURNING id
	`, acctID, older, older).Scan(&keyOldID).Error; err != nil {
		t.Fatalf("insert older key: %v", err)
	}
	if err := database.Raw(`
		INSERT INTO api_keys (account_id, name, api_key, api_secret, is_active, created_at, updated_at)
		VALUES (?, 'newer', 'k-new', 's-new', TRUE, ?, ?) RETURNING id
	`, acctID, newer, newer).Scan(&keyNewID).Error; err != nil {
		t.Fatalf("insert newer key: %v", err)
	}

	keysBefore, err := repo.GetActiveAPIKeysForProvider(ctx, "Binance")
	if err != nil || len(keysBefore) != 2 {
		t.Fatalf("keysBefore = (%+v, %v)", keysBefore, err)
	}
	if keysBefore[0].ID != keyNewID {
		t.Fatalf("expected newer key %d first before health check, got %d", keyNewID, keysBefore[0].ID)
	}

	// Simulate routine permission health check updating the older key second.
	if err := repo.UpdateAPIKeyPermissions(ctx, keyOldID, map[string]string{"hedge_positions": "granted"}, "", time.Now().UTC()); err != nil {
		t.Fatalf("UpdateAPIKeyPermissions: %v", err)
	}

	keysAfter, err := repo.GetActiveAPIKeysForProvider(ctx, "Binance")
	if err != nil || len(keysAfter) != 2 {
		t.Fatalf("keysAfter = (%+v, %v)", keysAfter, err)
	}
	if keysAfter[0].ID != keyNewID {
		t.Fatalf("permission health check reversed API key ordering: got key %d first, want %d", keysAfter[0].ID, keyNewID)
	}
}

func TestPauseNewTradesImmediatelyBlocksAdmissionPostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()

	if err := database.Exec(`
		CREATE TABLE IF NOT EXISTS app_settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT '',
			encrypted BOOLEAN NOT NULL DEFAULT FALSE,
			updated_by TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
	`).Error; err != nil {
		t.Fatalf("create app_settings: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Exec(`DELETE FROM app_settings WHERE key = ?`, SettingPauseNewTrades)
	})

	repo.WithTradeLimits(TradeLimits{Enabled: true, WorkersEnabled: true, MaxBTC: 0.01, MaxTrades24h: 3})

	// Unpaused: admission succeeds.
	unlock, err := repo.BeginTrade(ctx, 0.001)
	if err != nil {
		t.Fatalf("BeginTrade while unpaused: %v", err)
	}
	unlock()

	// Pause immediately in DB without restarting controller or changing TradeLimits.
	if err := repo.SetNewTradesPaused(ctx, true, "operator-bob"); err != nil {
		t.Fatalf("SetNewTradesPaused(true): %v", err)
	}
	if unlock, err := repo.BeginTrade(ctx, 0.001); !errors.Is(err, ErrNewTradesPaused) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("BeginTrade while paused: got err=%v, want ErrNewTradesPaused", err)
	}

	// Resume in DB: admission succeeds immediately.
	if err := repo.SetNewTradesPaused(ctx, false, "operator-bob"); err != nil {
		t.Fatalf("SetNewTradesPaused(false): %v", err)
	}
	unlock, err = repo.BeginTrade(ctx, 0.001)
	if err != nil {
		t.Fatalf("BeginTrade after resume: %v", err)
	}
	unlock()
}

func TestVerifyFiatArrivalEvidencePostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()

	if err := database.Exec(`
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT '';
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS is_active BOOLEAN NOT NULL DEFAULT TRUE;
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS notification_channels TEXT[];
		ALTER TABLE payment_methods ADD COLUMN IF NOT EXISTS is_active BOOLEAN NOT NULL DEFAULT TRUE;
		CREATE TABLE IF NOT EXISTS fiat_payment_events (
			id BIGSERIAL PRIMARY KEY,
			account_id BIGINT,
			matched_transaction_id BIGINT
		);
		CREATE TABLE IF NOT EXISTS fiat_transaction_confirmations (
			transaction_id BIGINT NOT NULL,
			account_id BIGINT NOT NULL,
			channel TEXT NOT NULL,
			payment_event_id BIGINT NOT NULL,
			PRIMARY KEY (transaction_id, channel)
		);
	`).Error; err != nil {
		t.Fatalf("create fiat tables: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Exec(`
			DELETE FROM fiat_transaction_confirmations;
			DELETE FROM fiat_payment_events;
			DELETE FROM payment_methods;
			DELETE FROM accounts;
		`)
	})

	var acctID int64
	if err := database.Raw(`
		INSERT INTO accounts (provider, is_active, notification_channels)
		VALUES ('WISE', TRUE, ARRAY['push','email']) RETURNING id
	`).Scan(&acctID).Error; err != nil {
		t.Fatalf("insert account: %v", err)
	}
	if err := database.Exec(`
		INSERT INTO payment_methods (name, account_id, is_active)
		VALUES ('Wise Instant', ?, TRUE)
	`, acctID).Error; err != nil {
		t.Fatalf("insert payment method: %v", err)
	}
	var eventID int64
	if err := database.Raw(`
		INSERT INTO fiat_payment_events (account_id, matched_transaction_id)
		VALUES (?, 77) RETURNING id
	`, acctID).Scan(&eventID).Error; err != nil {
		t.Fatalf("insert event: %v", err)
	}

	evBytes, _ := json.Marshal(map[string]any{
		"source":             "email",
		"provider":           "WISE",
		"source_event_id":    "mail-1",
		"payment_event_id":   eventID,
		"account_id":         acctID,
		"account_provider":   "WISE",
		"amount_minor":       1234,
		"currency":           "EUR",
		"required_channels":  []string{"email", "push"},
		"confirmed_channels": []string{"email", "push"},
		"matched_tx":         map[string]any{"id": 77, "payment_method": "Wise Instant"},
	})
	tx := &Transaction{
		ID:             77,
		FiatAmount:     12.34,
		FiatCurrency:   "EUR",
		PaymentMethod:  "Wise Instant",
		Status:         StatusDexFiatHasArrived,
		DexFiatArrival: evBytes,
	}

	// Missing durable confirmation rows in fiat_transaction_confirmations -> must reject.
	if err := repo.VerifyFiatArrivalEvidence(ctx, tx); !errors.Is(err, ErrInvalidFiatEvidence) {
		t.Fatalf("expected ErrInvalidFiatEvidence without confirmation rows, got %v", err)
	}

	// Only push confirmed (missing email) -> must still reject.
	if err := database.Exec(`
		INSERT INTO fiat_transaction_confirmations (transaction_id, account_id, channel, payment_event_id)
		VALUES (77, ?, 'push', ?)
	`, acctID, eventID).Error; err != nil {
		t.Fatalf("insert push confirmation: %v", err)
	}
	if err := repo.VerifyFiatArrivalEvidence(ctx, tx); !errors.Is(err, ErrInvalidFiatEvidence) {
		t.Fatalf("expected ErrInvalidFiatEvidence with only push confirmed, got %v", err)
	}

	// Both push and email confirmed -> passes!
	if err := database.Exec(`
		INSERT INTO fiat_transaction_confirmations (transaction_id, account_id, channel, payment_event_id)
		VALUES (77, ?, 'email', ?)
	`, acctID, eventID).Error; err != nil {
		t.Fatalf("insert email confirmation: %v", err)
	}
	if err := repo.VerifyFiatArrivalEvidence(ctx, tx); err != nil {
		t.Fatalf("VerifyFiatArrivalEvidence failed on valid durable evidence: %v", err)
	}
}
