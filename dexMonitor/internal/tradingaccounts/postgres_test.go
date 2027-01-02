package tradingaccounts

import (
	"database/sql"
	"encoding/base64"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// The other tests use SQLite, which has no enums. This one adds, edits and
// deletes every kind of account the Accounts page offers on the real schema
// (scripts/test-trading-postgres.sh dexMonitor).
func TestAccountsOnRealSchema(t *testing.T) {
	url := os.Getenv("ACCOUNTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set ACCOUNTS_TEST_DATABASE_URL to a disposable PostgreSQL database with the unified schema")
	}
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	repo := NewRepository(db)
	ctx := t.Context()

	created := map[int64]bool{}
	for _, tc := range []struct {
		provider, category         string // as the page sends them
		wantProvider, wantCategory string
		payment                    bool
	}{
		{"WISE", "Fiat Transmitter", "WISE", "Fiat Transmitter", true},
		{"Revolut", "", "Revolut", "Fiat Transmitter", true},
		{"Revolut", "Bank", "Revolut", "Bank", true},
		{"Sparkasse", "Bank", "Sparkasse", "Bank", true},
		{"Cold storage", "Wallet addresses", "Cold storage", "Wallet addresses", true},
		{"HodlHodl", "DEX", "HodlHodl", "DEX", false},
		{"Robosats", "DEX", "Robosats", "DEX", false},
		{"peach bitcoin", "", "Peach", "DEX", false},
		{"Kraken", "CEX", "Kraken", "CEX", false},
		{"Coinbase", "", "Coinbase", "CEX", false},
		{"Binance", "CEX", "Binance", "CEX", false},
		{"LND wallet", "", "LND wallet", "Uncategorized", false},
	} {
		channels := NotificationChannels{"push"}
		id, err := repo.Create(ctx, AccountPayload{Provider: tc.provider, Category: tc.category, Password: "first", NotificationChannels: &channels})
		if err != nil {
			t.Errorf("create %s/%s: %v", tc.provider, tc.category, err)
			continue
		}
		created[id] = true
		account, err := repo.Get(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", tc.provider, err)
		}
		if account.Provider != tc.wantProvider || account.Category != tc.wantCategory || (account.PaymentPriority > 0) != tc.payment {
			t.Errorf("%s/%s stored as %s/%s with priority %d", tc.provider, tc.category, account.Provider, account.Category, account.PaymentPriority)
		}
		if err := repo.Update(ctx, id, AccountPayload{Provider: tc.provider, Category: tc.category, Password: "second"}); err != nil {
			t.Errorf("update %s/%s: %v", tc.provider, tc.category, err)
		}
		if account, err = repo.Get(ctx, id); err != nil || account.Password == nil || *account.Password != "second" {
			t.Errorf("password of %s was not updated (%v)", tc.provider, err)
		}
	}

	if _, err := repo.Create(ctx, AccountPayload{Provider: "No Such Exchange", Category: "CEX"}); err == nil {
		t.Error("an unknown exchange was accepted")
	}
	for id := range created {
		if err := repo.Delete(ctx, id); err != nil {
			t.Errorf("delete account %d: %v", id, err)
		}
	}
	if left, err := repo.List(ctx); err != nil || len(left) != 0 {
		t.Errorf("%d accounts left after deleting all (%v)", len(left), err)
	}
}
