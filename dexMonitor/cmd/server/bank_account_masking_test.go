package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"commons/credentialcrypto"
	"dexmonitor/internal/tradingaccounts"
)

const bankAccountColumns = `
	account_id BIGINT NOT NULL,
	label TEXT,
	owner_name TEXT NOT NULL,
	currency TEXT NOT NULL,
	country TEXT,
	scheme TEXT NOT NULL,
	details_encrypted TEXT,
	is_active BOOLEAN NOT NULL DEFAULT TRUE,
	created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP`

func useBankAccountDB(t *testing.T, driver, dsn, createTable string) {
	t.Helper()
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	testDB, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	testDB.SetMaxOpenConns(1) // A temporary table belongs to one connection.
	original := db
	db = testDB
	t.Cleanup(func() {
		db = original
		_ = testDB.Close()
	})
	if _, err := testDB.Exec(createTable); err != nil {
		t.Fatal(err)
	}
}

func requireMaskedBankAccount(t *testing.T, row *tradingBankAccount) {
	t.Helper()
	if row.ID != 1 || row.OwnerName != tradingaccounts.MaskedSecret || row.Details["bic"] != tradingaccounts.MaskedSecret {
		t.Fatalf("bank account = %+v, want masked owner and details", row)
	}
}

func TestLoadedBankAccountIsMasked(t *testing.T) {
	useBankAccountDB(t, "sqlite", t.TempDir()+"/accounts.db", "CREATE TABLE bank_accounts (id INTEGER PRIMARY KEY,"+bankAccountColumns+")")
	owner, err := credentialcrypto.Encrypt("Synthetic Owner")
	if err != nil {
		t.Fatal(err)
	}
	details, err := credentialcrypto.Encrypt(`{"bic":"TESTDEFF"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO bank_accounts (id, account_id, owner_name, currency, scheme, details_encrypted) VALUES (1, 1, ?, 'EUR', 'iban_bic', ?)", owner, details); err != nil {
		t.Fatal(err)
	}
	row, err := loadTradingBankAccountByID(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	requireMaskedBankAccount(t, row)
}

// Saving a bank account answers with the stored row, which must not repeat the
// owner or the account details.
func TestSavedBankAccountIsReturnedMasked(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL not set")
	}
	useBankAccountDB(t, "pgx", url, "CREATE TEMP TABLE bank_accounts (id BIGSERIAL PRIMARY KEY,"+bankAccountColumns+")")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /accounts/{id}/bank_accounts", handleTradingAccountBankAccounts)
	mux.HandleFunc("PUT /bank_accounts/{id}", handleTradingBankAccountByID)
	const payload = `{"owner_name":"Synthetic Owner","currency":"EUR","scheme":"iban_bic","details":{"bic":"TESTDEFF"},"is_active":true}`
	for _, target := range []string{"POST /accounts/1/bank_accounts", "PUT /bank_accounts/1"} {
		method, path, _ := strings.Cut(target, " ")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(payload)))
		var row tradingBankAccount
		if err := json.Unmarshal(rec.Body.Bytes(), &row); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s (%v)", target, rec.Code, rec.Body, err)
		}
		requireMaskedBankAccount(t, &row)
	}
	stored, err := tradingAccounts().GetBankAccount(t.Context(), 1)
	if err != nil || stored.OwnerName != "Synthetic Owner" || stored.Details["bic"] != "TESTDEFF" {
		t.Fatalf("stored account = %+v, %v", stored, err)
	}
}
