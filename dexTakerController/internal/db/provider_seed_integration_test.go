package db

import (
	"context"
	"encoding/base64"
	"testing"

	"commons/credentialcrypto"
)

// accounts.provider is an enum on some databases and text on others.
func TestGetLatestSeedForProviderReadsEnumAndTextProviders(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	seed, err := credentialcrypto.Encrypt("abandon abandon about")
	if err != nil {
		t.Fatal(err)
	}
	for _, columnType := range []string{"account_provider", "TEXT"} {
		t.Run(columnType, func(t *testing.T) {
			repo, database := bisqPostgres(t)
			if err := database.Exec(`
				CREATE TYPE account_provider AS ENUM ('Kraken', 'Peach');
				ALTER TABLE accounts ADD COLUMN provider ` + columnType + `;
				CREATE TABLE seeds (id BIGSERIAL PRIMARY KEY, account_id BIGINT, seed_phrase TEXT, created_at TIMESTAMPTZ DEFAULT now());
				INSERT INTO accounts (provider) VALUES ('Peach');
				INSERT INTO seeds (account_id, seed_phrase) SELECT id, '` + seed + `' FROM accounts`).Error; err != nil {
				t.Fatal(err)
			}
			if got, err := repo.GetLatestSeedForProvider(context.Background(), "peach"); err != nil || got != "abandon abandon about" {
				t.Errorf("seed = %q, %v", got, err)
			}
		})
	}
}
