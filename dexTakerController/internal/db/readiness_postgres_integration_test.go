package db

import (
	"context"
	"encoding/json"
	"errors"
	"os"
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

	setupReservationTables(t, repo)
	repo.WithTradeLimits(TradeLimits{Enabled: true, MinProfitMinor: 1, MaxTradeLossCents: 100, MaxDailyLossCents: 200, WorkersEnabled: true, MaxBTC: 0.01, MaxTrades24h: 3})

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

	if err := database.Exec("UPDATE app_settings SET value='invalid' WHERE key=?", SettingPauseNewTrades).Error; err != nil {
		t.Fatal(err)
	}
	if paused, err := repo.IsNewTradesPaused(ctx); err == nil || !paused {
		t.Fatal("malformed pause setting allowed admission")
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

func TestQueuedFirstSpendPostgres(t *testing.T) {
	repo, _ := bisqPostgres(t)
	ctx := t.Context()
	repo.WithTradeLimits(TradeLimits{Enabled: true, MinProfitMinor: 1, MaxTradeLossCents: 100, MaxDailyLossCents: 200, WorkersEnabled: true, MaxBTC: 0.01, MaxTrades24h: 1})
	row := &Transaction{Dex: DexBisq, Status: StatusCexTradeflowStarted}
	if err := repo.CreateTransaction(row); err != nil {
		t.Fatal(err)
	}
	unlock, err := repo.LockExecution(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err = repo.CheckFirstSpend(ctx, row.ID, 0.01); err != nil {
		t.Fatalf("own admission counted twice: %v", err)
	}
	if err = repo.SetNewTradesPaused(ctx, true, "operator"); err != nil {
		t.Fatal(err)
	}
	if err = repo.CheckFirstSpend(ctx, row.ID, 0.01); !errors.Is(err, ErrNewTradesPaused) {
		t.Fatalf("paused: %v", err)
	}
	if err = repo.SetNewTradesPaused(ctx, false, "operator"); err != nil {
		t.Fatal(err)
	}
	if err = repo.CheckFirstSpend(ctx, row.ID, 0.01); err != nil {
		t.Fatal(err)
	}
	if err = repo.CheckFirstSpend(ctx, row.ID, 0.01000001); err == nil {
		t.Fatal("allowed over-cap spend")
	}
	if err = repo.CreateTransaction(&Transaction{Dex: DexBisq, Status: StatusCexTradeflowStarted}); err != nil {
		t.Fatal(err)
	}
	if err = repo.CheckFirstSpend(ctx, row.ID, 0.01); err == nil {
		t.Fatal("ignored conflicting admission")
	}
}

func TestVerifyFiatArrivalEvidencePostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()

	if err := database.Exec(`
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT '';
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS is_active BOOLEAN NOT NULL DEFAULT TRUE;
		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS notification_channels TEXT[];
		ALTER TABLE payment_methods ADD COLUMN IF NOT EXISTS is_active BOOLEAN NOT NULL DEFAULT TRUE;
		CREATE TYPE notification_channel AS ENUM ('push','email');
        CREATE TYPE fiat_currency AS ENUM ('EUR','USD');
        INSERT INTO transactions(id,status) VALUES (77,'DexFiatHasArrived');
    `).Error; err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"schema/25_fiat_payment_events.sql", "migrations/20261221120000_operator_verification_reason.sql"} {
		raw, err := os.ReadFile("../../../dexUnifiedApi/db/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.Exec(string(raw)).Error; err != nil {
			t.Fatal(err)
		}
	}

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
	event := func(source, id string) int64 {
		var key int64
		if err := database.Raw(`INSERT INTO fiat_payment_events
            (source,provider,account_id,source_event_id,matched_transaction_id,amount_minor,currency,received_timestamp,status,raw_message_hash)
            VALUES (?,'WISE',?,?,77,1234,'EUR',now(),'confirmed_waiting',repeat('a',64)) RETURNING id`, source, acctID, id).Scan(&key).Error; err != nil {
			t.Fatal(err)
		}
		return key
	}
	pushID, eventID := event("push", "push-1"), event("email", "mail-1")
	var approvalID int64
	if err := database.Raw(`INSERT INTO fiat_payment_confirmation_requests(transaction_id,payment_event_id,reason,message_text,decision_status)
        VALUES(77,?,'operator_verification','test','approved') RETURNING id`, eventID).Scan(&approvalID).Error; err != nil {
		t.Fatal(err)
	}
	evBytes, _ := json.Marshal(map[string]any{
		"source":              "email",
		"provider":            "WISE",
		"source_event_id":     "mail-1",
		"payment_event_id":    eventID,
		"approval_request_id": approvalID,
		"account_id":          acctID,
		"account_provider":    "WISE",
		"amount_minor":        1234,
		"currency":            "EUR",
		"required_channels":   []string{"email", "push"},
		"confirmed_channels":  []string{"email", "push"},
		"matched_tx":          map[string]any{"id": 77, "payment_method": "Wise Instant"},
	})
	tx := &Transaction{
		ID:             77,
		FiatAmount:     12.34,
		FiatCurrency:   "EUR",
		PaymentMethod:  "Wise Instant",
		Status:         StatusDexFiatHasArrived,
		DexFiatArrival: evBytes,
	}

	tx.DexOfferCreation, _ = json.Marshal(map[string]any{"tradeflow_order": map[string]any{"fiat_account_id": acctID}})
	// Missing durable confirmation rows in fiat_transaction_confirmations -> must reject.
	if err := repo.VerifyFiatArrivalEvidence(ctx, tx); !errors.Is(err, ErrInvalidFiatEvidence) {
		t.Fatalf("expected ErrInvalidFiatEvidence without confirmation rows, got %v", err)
	}

	// Only push confirmed (missing email) -> must still reject.
	if err := database.Exec(`
		INSERT INTO fiat_transaction_confirmations (transaction_id, account_id, channel, payment_event_id)
		VALUES (77, ?, 'push', ?)
	`, acctID, pushID).Error; err != nil {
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
	original := tx.DexOfferCreation
	for _, bad := range []json.RawMessage{nil, json.RawMessage(`{"bisq_execution":{"version":2,"local_account_id":9999}}`), json.RawMessage(`{"tradeflow_order":{"fiat_account_id":9999}}`)} {
		tx.DexOfferCreation = bad
		if err := repo.VerifyFiatArrivalEvidence(ctx, tx); !errors.Is(err, ErrInvalidFiatEvidence) {
			t.Fatal("unbound or changed account accepted")
		}
	}
	tx.DexOfferCreation = original

	for _, q := range []string{
		"UPDATE accounts SET notification_channels=ARRAY['email'] WHERE provider='WISE'",
		"UPDATE fiat_payment_events SET amount_minor=9999 WHERE source='push'",
		"UPDATE fiat_payment_events SET amount_minor=NULL WHERE source='email'",
		"UPDATE fiat_payment_events SET currency=NULL WHERE source='email'",
		"UPDATE fiat_payment_events SET currency='USD' WHERE source='push'",
		"UPDATE fiat_payment_events SET source='push' WHERE source='email'",
		"UPDATE fiat_payment_events SET source_event_id='wrong' WHERE source='email'",
		"UPDATE fiat_payment_confirmation_requests SET decision_status='pending'",
	} {
		t.Run(q, func(t *testing.T) {
			testDB := database.Begin()
			defer testDB.Rollback()
			if err := testDB.Exec(q).Error; err != nil {
				t.Fatal(err)
			}
			if err := NewTransactionRepository(testDB).VerifyFiatArrivalEvidence(ctx, tx); !errors.Is(err, ErrInvalidFiatEvidence) {
				t.Fatalf("accepted corrupted payment: %v", err)
			}
		})
	}

	// Dropping fiat_transaction_confirmations must fail closed (never silently skip).
	if err := database.Exec(`DROP TABLE fiat_transaction_confirmations`).Error; err != nil {
		t.Fatalf("drop fiat_transaction_confirmations: %v", err)
	}
	if err := repo.VerifyFiatArrivalEvidence(ctx, tx); !errors.Is(err, ErrInvalidFiatEvidence) {
		t.Fatalf("expected ErrInvalidFiatEvidence when table is missing, got %v", err)
	}
}

func TestIsNewTradesPausedFailsClosedWhenAppSettingsMissingPostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()

	if err := database.Exec(`DROP TABLE IF EXISTS app_settings`).Error; err != nil {
		t.Fatalf("drop app_settings: %v", err)
	}
	paused, err := repo.IsNewTradesPaused(ctx)
	if err == nil || !paused {
		t.Fatalf("IsNewTradesPaused with missing table = (%v, %v), want (true, non-nil error)", paused, err)
	}
}
