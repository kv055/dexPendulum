package dbutil_test

import (
	"database/sql"
	"strings"
	"sync"
	"testing"

	dbutil "dexunifiedapi/db"
	"dexunifiedapi/internal/testdb"
)

// TestSensitiveTablePrivileges pins what every service role can do with the
// tables that hold logins, credentials and signing state.
func TestSensitiveTablePrivileges(t *testing.T) {
	db := testdb.Open(t)
	cfg := bootstrapTestConfig(t, db)
	if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
		t.Fatalf("EnsureAppRoles: %v", err)
	}

	const all = "SELECT INSERT UPDATE DELETE"
	want := map[string]map[string]string{
		"seeds":               {"dex_monitor": all, "dex_taker_controller": "SELECT INSERT"},
		"api_keys":            {"dex_monitor": all, "dex_taker_controller": "SELECT"},
		"sessions":            {"dex_monitor": all},
		"app_users":           {"dex_monitor": all},
		"totp_secrets":        {"dex_monitor": all, "dex_fiat_controller": "SELECT INSERT UPDATE"},
		"passkey_credentials": {"dex_monitor": all, "dex_fiat_controller": "SELECT INSERT DELETE"},
		"peach_nonce_claims":  {"dex_taker_controller": "SELECT INSERT"},
	}
	for table, roles := range want {
		for _, role := range []string{"dex_monitor", "dex_taker_controller", "dex_fiat_controller"} {
			for _, privilege := range strings.Fields(all) {
				var got bool
				if err := db.DB.QueryRow(`SELECT has_table_privilege($1, $2, $3)`, role, "public."+table, privilege).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if allowed := strings.Contains(roles[role], privilege); got != allowed {
					t.Errorf("%s %s on %s = %v, want %v", role, privilege, table, got, allowed)
				}
			}
		}
	}
}

// TestSensitiveTableStatements runs the services' own statements as their roles.
func TestSensitiveTableStatements(t *testing.T) {
	db := testdb.Open(t)
	if err := dbutil.EnsureAppRoles(db, bootstrapTestConfig(t, db)); err != nil {
		t.Fatalf("EnsureAppRoles: %v", err)
	}
	if _, err := db.DB.Exec(`
		INSERT INTO accounts (id, provider) VALUES (9001, 'WISE');
		INSERT INTO api_keys (id, account_id, name, api_key, api_secret) VALUES (9001, 9001, 'k', 'key', 'secret');
	`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		role, statement string
		denied          bool
	}{
		{role: "dex_taker_controller", statement: `INSERT INTO seeds (account_id, seed_phrase, wallet_created_at) VALUES (9001, 'x', NULL)`},
		{role: "dex_taker_controller", statement: `UPDATE api_keys SET permissions = '{}'::jsonb, permissions_checked_at = now(), permission_check_error = NULLIF('', '') WHERE id = 9001`},
		{role: "dex_taker_controller", statement: `UPDATE api_keys SET api_key = 'other' WHERE id = 9001`, denied: true},
		{role: "dex_taker_controller", statement: `INSERT INTO peach_nonce_claims (seller_public_nonce, buyer_public_nonce, message_hash) VALUES ('s', 'b', 'm') ON CONFLICT (seller_public_nonce) DO NOTHING`},
		{role: "dex_taker_controller", statement: `UPDATE peach_nonce_claims SET message_hash = 'other'`, denied: true},
		{role: "dex_taker_controller", statement: `DELETE FROM peach_nonce_claims`, denied: true},
		{role: "dex_taker_controller", statement: `SELECT 1 FROM sessions`, denied: true},
		{role: "dex_fiat_controller", statement: `INSERT INTO totp_secrets (account_id, secret, is_active) VALUES (9001, 'x', TRUE)`},
		{role: "dex_fiat_controller", statement: `UPDATE totp_secrets SET secret = 'y'`},
		{role: "dex_fiat_controller", statement: `DELETE FROM passkey_credentials`},
		{role: "dex_fiat_controller", statement: `INSERT INTO passkey_credentials (account_id, credential_id, rp_id, private_key_pkcs8, user_handle, sign_count, is_active) VALUES (9001, 'c', 'r', 'p', 'u', 0, TRUE)`},
		{role: "dex_fiat_controller", statement: `SELECT 1 FROM seeds`, denied: true},
		{role: "dex_fiat_controller", statement: `SELECT 1 FROM app_users`, denied: true},
		{role: "dex_monitor", statement: `UPDATE api_keys SET api_key = 'rotated' WHERE id = 9001`},
		{role: "dex_monitor", statement: `DELETE FROM accounts WHERE id = 9001`},
	} {
		err := execAsRole(db.DB, tc.role, tc.statement)
		if denied := err != nil && strings.Contains(err.Error(), "permission denied"); denied != tc.denied || (err != nil && !denied) {
			t.Errorf("%s: %s: err=%v, want denied=%v", tc.role, tc.statement, err, tc.denied)
		}
	}
}

// TestPrivilegeReconciliationIsAtomic reads as another connection would while
// the roles are reconciled over and over, from several processes at once.
func TestPrivilegeReconciliationIsAtomic(t *testing.T) {
	db := testdb.Open(t)
	cfg := bootstrapTestConfig(t, db)
	if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
		t.Fatalf("EnsureAppRoles: %v", err)
	}
	done := make(chan struct{})
	var workers sync.WaitGroup
	for range 3 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 5 {
				if err := dbutil.ReconcileTablePrivileges(db); err != nil {
					t.Errorf("ReconcileTablePrivileges: %v", err)
				}
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for range 5 {
			if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
				t.Errorf("EnsureAppRoles: %v", err)
			}
		}
	}()
	go func() { workers.Wait(); close(done) }()
	for {
		var exposed bool
		if err := db.DB.QueryRow(`SELECT has_table_privilege('dex_fiat_controller', 'public.seeds', 'SELECT')
			OR has_table_privilege('dex_taker_controller', 'public.peach_nonce_claims', 'DELETE')
			OR has_table_privilege('dex_monitor', 'public.transactions', 'UPDATE')`).Scan(&exposed); err != nil {
			t.Fatal(err)
		}
		if exposed {
			t.Fatal("excess privileges were visible during reconciliation")
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

func bootstrapTestConfig(t *testing.T, db *dbutil.DB) dbutil.RoleBootstrapConfig {
	t.Helper()
	var name string
	if err := db.DB.QueryRow(`SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return dbutil.RoleBootstrapConfig{
		DatabaseName:            name,
		UnifiedAPIPassword:      "u-pass-1234",
		MonitorPassword:         "m-pass-1234",
		TakerControllerPassword: "t-pass-1234",
		FiatControllerPassword:  "f-pass-1234",
	}
}

func execAsRole(db *sql.DB, role, statement string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("SET LOCAL ROLE " + role); err != nil {
		return err
	}
	if _, err := tx.Exec(statement); err != nil {
		return err
	}
	return tx.Commit()
}
