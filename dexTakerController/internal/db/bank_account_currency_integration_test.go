package db

import (
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"commons/credentialcrypto"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The buyer must be given the account in the trade's own currency, never simply
// the oldest one. Needs the migrated schema because currency is an enum there.
func TestBankAccountMatchesTradeCurrency(t *testing.T) {
	dsn := os.Getenv("DEX_CONNECTIONS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set DEX_CONNECTIONS_TEST_DATABASE_URL to a disposable, fully migrated PostgreSQL database")
	}
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	tx := database.Begin()
	t.Cleanup(func() { tx.Rollback() })
	ctx := context.Background()

	var accountID int64
	if err := tx.Raw(`INSERT INTO accounts (provider, category, is_active) VALUES ('N26', 'Bank', true) RETURNING id`).Scan(&accountID).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Exec(`INSERT INTO payment_methods (name, category, account_id, is_active) VALUES ('ZZ Bank Test', 'Bank', ?, true)`, accountID).Error; err != nil {
		t.Fatal(err)
	}
	for _, currency := range []string{"EUR", "CHF"} {
		details, err := credentialcrypto.Encrypt(`{"iban":"IBAN-` + currency + `"}`)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := credentialcrypto.Encrypt("Test Owner")
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Exec(`INSERT INTO bank_accounts (account_id, owner_name, currency, scheme, details_encrypted) VALUES (?, ?, ?, 'iban_bic', ?)`, accountID, owner, currency, details).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo := NewTransactionRepository(tx)

	for asked, want := range map[string]string{"EUR": "EUR", "CHF": "CHF", "chf": "CHF", "": "EUR"} {
		vars, err := repo.GetChatTemplateVariables(ctx, "ZZ Bank Test", asked)
		if err != nil || vars["currency"] != want || !strings.Contains(vars["details_encrypted"], "IBAN-"+want) {
			t.Errorf("chat details for %q = %v, %v; want the %s account", asked, vars, err, want)
		}
		info, err := repo.GetPeachAccountPayoutInfo(ctx, "ZZ Bank Test", asked)
		if err != nil || info == nil || info.BankDetails["iban"] != "IBAN-"+want {
			t.Errorf("Peach details for %q = %+v, %v; want the %s account", asked, info, err, want)
		}
	}
	// USD has no account; XYZ is not even a value of the currency enum.
	for _, asked := range []string{"USD", "XYZ"} {
		if _, err := repo.GetChatTemplateVariables(ctx, "ZZ Bank Test", asked); err == nil || !strings.Contains(err.Error(), "no "+asked+" bank account") {
			t.Errorf("chat details for %s: err = %v, want a refusal", asked, err)
		}
		info, err := repo.GetPeachAccountPayoutInfo(ctx, "ZZ Bank Test", asked)
		if err != nil || info == nil || len(info.BankDetails) != 0 {
			t.Errorf("Peach details for %s = %+v, %v; want no bank details", asked, info, err)
		}
	}
}
