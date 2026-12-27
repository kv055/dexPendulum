package paymentmethods

import (
	"database/sql"
	"errors"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestOpenSaleProtectsReceivingAccount(t *testing.T) {
	url := os.Getenv("PAYMENT_METHOD_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	pool, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	if _, err := pool.Exec(`CREATE TEMP TABLE payment_methods(id bigint,name text,merge_regex text,category text,account_id bigint,is_active bool,priority int,alias_list text[],updated_at timestamptz);
 CREATE TEMP TABLE accounts(id bigint,category text,is_active bool,updated_at timestamptz);
 CREATE TEMP TABLE transactions(payment_method text,direction text,deleted_at timestamptz,transaction_complete bool,dex_offer_creation jsonb);
 INSERT INTO payment_methods(id,name,account_id) VALUES(1,'SEPA',2),(2,'transfer',4);
 INSERT INTO transactions VALUES('SEPA','bid',NULL,false,'{"tradeflow_order":{"fiat_account_id":2}}')`); err != nil {
		t.Fatal(err)
	}
	repo := &Repo{DB: pool}
	account := int64(3)
	var validation ValidationError
	if err := repo.Update(t.Context(), 1, UpdatePayload{Category: "Bank", AccountID: &account}); !errors.As(err, &validation) {
		t.Fatalf("expected remap rejection: %v", err)
	}
	if err := repo.Update(t.Context(), 2, UpdatePayload{Category: "Bank", AccountID: &account, AliasList: []string{"SEPA"}}); !errors.As(err, &validation) {
		t.Fatalf("expected alias rejection: %v", err)
	}
	if _, err := pool.Exec("UPDATE transactions SET transaction_complete=true"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Update(t.Context(), 1, UpdatePayload{Category: "Bank", AccountID: &account}); err != nil {
		t.Fatal(err)
	}
}
