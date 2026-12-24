package db

import (
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

// TestTelegramSettingsUpdatePersistsAndBumpsVersion exercises the repository
// against a real Postgres. Skipped unless DEXTAKER_TEST_DB is set to a DSN whose
// role can create the telegram_settings table.
func TestTelegramSettingsUpdatePersistsAndBumpsVersion(t *testing.T) {
	dsn := os.Getenv("DEXTAKER_TEST_DB")
	if dsn == "" {
		t.Skip("set DEXTAKER_TEST_DB to run the Postgres integration test")
	}
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	gormDB, err := InitDB(dsn)
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	defer Close(gormDB)
	ctx := context.Background()

	if err := gormDB.Exec(`
CREATE TABLE IF NOT EXISTS telegram_settings (
    id INT PRIMARY KEY DEFAULT 1,
    bot_token TEXT NOT NULL DEFAULT '',
    chat_id TEXT NOT NULL DEFAULT '',
    dextaker_webhook_url TEXT NOT NULL DEFAULT '',
    pushpush_webhook_url TEXT NOT NULL DEFAULT '',
    config_version BIGINT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT telegram_settings_single_row CHECK (id = 1)
)`).Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	gormDB.Exec(`DELETE FROM telegram_settings`)

	repo := NewTelegramSettingsRepository(gormDB)

	// Row starts absent.
	if _, err := repo.Get(ctx); err != ErrTelegramSettingsNotFound {
		t.Fatalf("expected ErrTelegramSettingsNotFound, got %v", err)
	}

	chatID := "123"
	dextaker := "https://h/wh"
	updated, err := repo.Update(ctx, TelegramSettingsUpdate{
		BotToken:           strPtr("tok"),
		ChatID:             &chatID,
		DextakerWebhookURL: &dextaker,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.ConfigVersion != 1 {
		t.Errorf("first version = %d, want 1", updated.ConfigVersion)
	}
	if updated.BotToken != "tok" || updated.ChatID != "123" {
		t.Errorf("row = %+v", updated)
	}
	// Stored column must be encrypted at rest, never plaintext.
	var storedRaw string
	if err := gormDB.Raw(`SELECT bot_token FROM telegram_settings WHERE id = 1`).Scan(&storedRaw).Error; err != nil {
		t.Fatalf("read raw bot_token: %v", err)
	}
	if !strings.HasPrefix(storedRaw, "enc:v1:") || strings.Contains(storedRaw, "tok") {
		t.Fatalf("stored bot_token is not encrypted at rest: %q", storedRaw)
	}

	// Second update bumps the version.
	pushpush := "https://h/pp"
	updated2, err := repo.Update(ctx, TelegramSettingsUpdate{PushpushWebhookURL: &pushpush})
	if err != nil {
		t.Fatalf("Update 2: %v", err)
	}
	if updated2.ConfigVersion != 2 {
		t.Errorf("second version = %d, want 2", updated2.ConfigVersion)
	}
	if updated2.PushpushWebhookURL != "https://h/pp" {
		t.Errorf("pushpush url = %q", updated2.PushpushWebhookURL)
	}
	// Untouched fields preserved.
	if updated2.BotToken != "tok" || updated2.ChatID != "123" || updated2.DextakerWebhookURL != "https://h/wh" {
		t.Errorf("untouched fields changed: %+v", updated2)
	}

	// ConfigVersion read primitive agrees.
	if v, err := repo.ConfigVersion(ctx); err != nil || v != 2 {
		t.Fatalf("ConfigVersion = %v err=%v, want 2", v, err)
	}

	// Legacy plaintext migration upgrades in place without bumping config_version.
	if err := gormDB.Exec(`UPDATE telegram_settings SET bot_token = 'legacy-plain' WHERE id = 1`).Error; err != nil {
		t.Fatalf("seed legacy plaintext: %v", err)
	}
	if err := repo.EncryptLegacyBotToken(ctx); err != nil {
		t.Fatalf("EncryptLegacyBotToken: %v", err)
	}
	if err := gormDB.Raw(`SELECT bot_token FROM telegram_settings WHERE id = 1`).Scan(&storedRaw).Error; err != nil {
		t.Fatalf("read migrated bot_token: %v", err)
	}
	if !strings.HasPrefix(storedRaw, "enc:v1:") {
		t.Fatalf("migrated bot_token not encrypted: %q", storedRaw)
	}
	gotAfter, err := repo.Get(ctx)
	if err != nil {
		t.Fatalf("Get after migration: %v", err)
	}
	if gotAfter.BotToken != "legacy-plain" || gotAfter.ConfigVersion != 2 {
		t.Fatalf("after migration: got=%+v", gotAfter)
	}
}

func strPtr(s string) *string { return &s }
