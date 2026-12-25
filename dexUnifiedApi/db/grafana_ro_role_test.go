package dbutil_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	dbutil "dexunifiedapi/db"
	"dexunifiedapi/internal/testdb"
)

func grafanaRoleConfig(db *dbutil.DB, t *testing.T, password string) dbutil.RoleBootstrapConfig {
	t.Helper()
	var name string
	if err := db.QueryRow(`SELECT current_database()`).Scan(&name); err != nil {
		t.Fatalf("current database: %v", err)
	}
	return dbutil.RoleBootstrapConfig{
		DatabaseName:            name,
		UnifiedAPIPassword:      "unified",
		MonitorPassword:         "monitor",
		TakerControllerPassword: "mm",
		FiatControllerPassword:  "fiat",
		GrafanaROPassword:       password,
	}
}

func asGrafanaRole(t *testing.T, db *dbutil.DB, query string) error {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET ROLE dex_grafana_ro`); err != nil {
		t.Fatalf("set role: %v", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `RESET ROLE`) }()
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

func TestGrafanaRORoleReadsOnlyAnalyticsData(t *testing.T) {
	db := testdb.Open(t)
	cfg := grafanaRoleConfig(db, t, "grafana-secret")

	// Simulate an upgraded database that previously had legacy broad grants and
	// default privileges; EnsureAppRoles must revoke them cleanly.
	if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
		t.Fatalf("bootstrap roles: %v", err)
	}
	if _, err := db.Exec(`GRANT SELECT ON ALL TABLES IN SCHEMA public TO dex_grafana_ro`); err != nil {
		t.Fatalf("seed legacy broad grant: %v", err)
	}
	if _, err := db.Exec(`ALTER DEFAULT PRIVILEGES FOR ROLE dex_unified_api IN SCHEMA public GRANT SELECT ON TABLES TO dex_grafana_ro`); err != nil {
		t.Fatalf("seed legacy default privilege: %v", err)
	}
	// Re-reconciliation must strip legacy grants and default privileges.
	if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
		t.Fatalf("re-bootstrap roles: %v", err)
	}

	allowed := []string{
		`SELECT * FROM offers`,
		`SELECT * FROM order_lifecycle`,
		`SELECT * FROM ohlc`,
		`SELECT * FROM snapshots`,
		`SELECT * FROM snapshot_log`,
		`SELECT * FROM payment_methods`,
		`SELECT * FROM mm_cex_provider_policies`,
		`SELECT * FROM fiat_phone_heartbeats`,
		// Queries used by deploy/monitoring/grafana/dashboards/Trading/business-pnl.json.
		`SELECT created_at, total_transaction_pnl, status, total_transaction_time_elapsed FROM transactions WHERE deleted_at IS NULL`,
		`SELECT received_at, updated_at, app, status, amount, currency, sender, matched_tx_id FROM fiat_tx_push_logs`,
	}
	for _, query := range allowed {
		if err := asGrafanaRole(t, db, query); err != nil {
			t.Errorf("grafana role cannot run %q: %v", query, err)
		}
	}

	denied := []string{
		`SELECT * FROM sessions`,
		`SELECT token FROM sessions`,
		`SELECT * FROM app_users`,
		`SELECT * FROM api_keys`,
		`SELECT * FROM accounts`,
		`SELECT * FROM seeds`,
		`SELECT * FROM bank_accounts`,
		`SELECT * FROM totp_secrets`,
		`SELECT * FROM passkey_credentials`,
		`SELECT * FROM telegram_settings`,
		`SELECT * FROM app_settings`,
		`SELECT * FROM bisq_account_file_backups`,
		`SELECT * FROM lnd_channel_backups`,
		`SELECT * FROM wallet_addresses`,
		`SELECT * FROM transactional_liquidity_settings`,
		`SELECT * FROM transactions`,
		`SELECT counterparty_payment_info FROM transactions`,
		`SELECT dex_fiat_arrival FROM transactions`,
		`SELECT dex_offer_creation FROM transactions`,
		`SELECT cex_transaction_details FROM transactions`,
		`SELECT * FROM fiat_tx_push_logs`,
		`SELECT raw FROM fiat_tx_push_logs`,
		`SELECT text FROM fiat_tx_push_logs`,
		`INSERT INTO ohlc (time, open, high, low, close) VALUES (now(), 1, 1, 1, 1)`,
		`UPDATE offers SET is_live = FALSE`,
		`DELETE FROM snapshot_log`,
	}
	for _, query := range denied {
		err := asGrafanaRole(t, db, query)
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("grafana role must not run %q (err %v)", query, err)
		}
	}

	// Verify future tables created by dex_unified_api are not automatically
	// exposed to dex_grafana_ro.
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET ROLE dex_unified_api`); err != nil {
		t.Fatalf("set role dex_unified_api: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE future_secret_table (secret text)`); err != nil {
		t.Fatalf("create future table: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `RESET ROLE`)
	if err := asGrafanaRole(t, db, `SELECT * FROM future_secret_table`); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("grafana role must not read future tables created by dex_unified_api (err %v)", err)
	}
}

func TestGrafanaRORoleIsOptional(t *testing.T) {
	db := testdb.Open(t)
	if err := dbutil.EnsureAppRoles(db, grafanaRoleConfig(db, t, "")); err != nil {
		t.Fatalf("bootstrap roles without a grafana password: %v", err)
	}
	var exists bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname = 'dex_grafana_ro')`).Scan(&exists); err != nil && err != sql.ErrNoRows {
		t.Fatalf("check role: %v", err)
	}
	if exists {
		if err := asGrafanaRole(t, db, `SELECT * FROM offers`); err == nil {
			t.Fatal("unprovisioned grafana role can read offers in a fresh database")
		}
	}
}
