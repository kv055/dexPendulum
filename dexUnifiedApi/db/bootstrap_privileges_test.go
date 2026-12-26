package dbutil_test

import (
	"os"
	"testing"

	dbutil "dexunifiedapi/db"
	"dexunifiedapi/internal/testdb"
)

func TestReconcileTransactionPrivileges(t *testing.T) {
	var db *dbutil.DB
	if dsn := os.Getenv("BOOTSTRAP_TEST_DATABASE_URL"); dsn != "" {
		var err error
		db, err = dbutil.Open(dsn)
		if err != nil {
			t.Fatalf("open BOOTSTRAP_TEST_DATABASE_URL: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		if err := dbutil.EnsureUnifiedSchema(db); err != nil {
			t.Fatalf("EnsureUnifiedSchema: %v", err)
		}
	} else {
		db = testdb.Open(t)
	}

	var dbName string
	if err := db.DB.QueryRow(`SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatalf("current_database: %v", err)
	}
	err := dbutil.EnsureAppRoles(db, dbutil.RoleBootstrapConfig{
		DatabaseName:            dbName,
		UnifiedAPIPassword:      "u-pass-1234",
		MonitorPassword:         "m-pass-1234",
		TakerControllerPassword: "t-pass-1234",
		FiatControllerPassword:  "f-pass-1234",
	})
	if err != nil {
		t.Fatalf("EnsureAppRoles: %v", err)
	}

	assertTablePriv := func(role, priv string, want bool) {
		t.Helper()
		var got bool
		if err := db.DB.QueryRow(`SELECT has_table_privilege($1, 'public.transactions', $2)`, role, priv).Scan(&got); err != nil {
			t.Fatalf("has_table_privilege(%s, %s): %v", role, priv, err)
		}
		if got != want {
			t.Errorf("role %s table privilege %s on transactions = %v, want %v", role, priv, got, want)
		}
	}
	assertColUpdate := func(role, col string, want bool) {
		t.Helper()
		var got bool
		if err := db.DB.QueryRow(`SELECT has_column_privilege($1, 'public.transactions', $2, 'UPDATE')`, role, col).Scan(&got); err != nil {
			t.Fatalf("has_column_privilege(%s, %s): %v", role, col, err)
		}
		if got != want {
			t.Errorf("role %s UPDATE privilege on transactions.%s = %v, want %v", role, col, got, want)
		}
	}

	// dex_monitor: zero write privileges on transactions.
	assertTablePriv("dex_monitor", "SELECT", true)
	assertTablePriv("dex_monitor", "INSERT", false)
	assertTablePriv("dex_monitor", "DELETE", false)
	assertColUpdate("dex_monitor", "status", false)
	assertColUpdate("dex_monitor", "transaction_complete", false)
	assertColUpdate("dex_monitor", "dex_btc_release", false)

	// dex_fiat_controller: only updates status, status_reason, dex_fiat_arrival, updated_at.
	assertTablePriv("dex_fiat_controller", "SELECT", true)
	assertTablePriv("dex_fiat_controller", "INSERT", false)
	assertTablePriv("dex_fiat_controller", "DELETE", false)
	assertColUpdate("dex_fiat_controller", "status", true)
	assertColUpdate("dex_fiat_controller", "status_reason", true)
	assertColUpdate("dex_fiat_controller", "dex_fiat_arrival", true)
	assertColUpdate("dex_fiat_controller", "updated_at", true)
	assertColUpdate("dex_fiat_controller", "transaction_complete", false)
	assertColUpdate("dex_fiat_controller", "dex_btc_release", false)
	assertColUpdate("dex_fiat_controller", "dex_offer_creation", false)
	assertColUpdate("dex_fiat_controller", "cex_counter_position_open_details", false)

	// dex_taker_controller: full lifecycle write privileges.
	assertTablePriv("dex_taker_controller", "INSERT", true)
	assertColUpdate("dex_taker_controller", "status", true)
	assertColUpdate("dex_taker_controller", "transaction_complete", true)
	assertColUpdate("dex_taker_controller", "dex_btc_release", true)
}
