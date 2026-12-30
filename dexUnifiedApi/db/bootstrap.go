package dbutil

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
)

const (
	roleUnifiedAPI      = "dex_unified_api"
	roleMonitor         = "dex_monitor"
	roleTakerController = "dex_taker_controller"
	roleFiatController  = "dex_fiat_controller"
	roleGrafanaRO       = "dex_grafana_ro"
	roleMonitorPublic   = "dex_monitor_public"
)

// retiredRoles are login roles no release uses any more. Each reconciliation
// drops them (contract step of a rename) once the replacing role is live:
// dex_mm_controller was replaced by dex_taker_controller in PR #112.
var retiredRoles = []string{"dex_mm_controller"}

// monitorPublicTables are the market tables the public monitor
// (dexmonitor-public) reads in full. Nothing else is readable for that role.
var monitorPublicTables = []string{
	"offers",
	"order_lifecycle",
	"ohlc",
	"snapshots",
	"snapshot_log",
	"payment_methods",
	"mm_cex_provider_policies",
}

// monitorPublicColumns are the only columns of operator tables the public
// monitor reads: the capability store needs which exchanges have an active,
// recently checked key, never the key, secret, login or contact details.
var monitorPublicColumns = []struct {
	table   string
	columns string
}{
	{table: "accounts", columns: "id, provider, category, is_active"},
	{table: "api_keys", columns: "id, account_id, is_active, permissions, permissions_checked_at, permission_check_error"},
}

// sensitiveTables lists what each service may do with tables that hold logins,
// credentials or signing state. A role that is named with no privileges gets
// none. dex_unified_api owns the schema and is never restricted here, and a role
// that is not named keeps its ordinary read and write access. Before a service
// starts using one of these tables, add the privilege it needs.
var sensitiveTables = []struct {
	table  string
	grants map[string]string
}{
	// Monitor edits seeds. The taker reads them to sign and stores the LND seed.
	{table: "seeds", grants: map[string]string{
		roleTakerController: "SELECT, INSERT",
		roleFiatController:  "",
	}},
	// The taker records the result of a permission check, never the key itself.
	{table: "api_keys", grants: map[string]string{
		roleTakerController: "SELECT, UPDATE (permissions, permissions_checked_at, permission_check_error)",
		roleFiatController:  "",
	}},
	{table: "sessions", grants: map[string]string{
		roleTakerController: "",
		roleFiatController:  "",
	}},
	{table: "app_users", grants: map[string]string{
		roleTakerController: "",
		roleFiatController:  "",
	}},
	// The fiat controller's scraper logs in to banks with these two.
	{table: "totp_secrets", grants: map[string]string{
		roleTakerController: "",
		roleFiatController:  "SELECT, INSERT, UPDATE",
	}},
	{table: "passkey_credentials", grants: map[string]string{
		roleTakerController: "",
		roleFiatController:  "SELECT, INSERT, DELETE",
	}},
	// A claim must never be changed or removed: that would allow a second
	// signature with the same nonce.
	{table: "peach_nonce_claims", grants: map[string]string{
		roleMonitor:         "",
		roleTakerController: "SELECT, INSERT",
		roleFiatController:  "",
	}},
}

// grafanaROTables are the non-secret market and telemetry tables that
// Grafana's postgres-dexarb datasource reads in full. Every other table stays
// denied so a Grafana Viewer / GRAFANA_AGENT_TOKEN can never query sessions,
// credentials, seeds, backups, or counterparty PII.
var grafanaROTables = []string{
	"offers",
	"order_lifecycle",
	"ohlc",
	"snapshots",
	"snapshot_log",
	"payment_methods",
	"mm_cex_provider_policies",
	"fiat_phone_heartbeats",
}

// grafanaROColumns are the strictly non-secret, non-PII analytics columns on
// operational tables used by Grafana dashboards (e.g. business-pnl.json).
// Sensitive JSON blobs (dex_offer_creation, counterparty_payment_info,
// dex_fiat_arrival, cex_transaction_details, fiat_tx_push_logs.raw/title/text)
// remain unreadable by dex_grafana_ro.
var grafanaROColumns = []struct {
	table   string
	columns string
}{
	{
		table: "transactions",
		columns: "id, direction, fiat_amount, fiat_currency, cex, cex_hedging_position, dex, status, payment_method, " +
			"trade_mode, btc_pool_target_btc, btc_required_liquidity, btc_pool_refill_status, " +
			"cex_bitcoin_amount, cex_transaction_timestamp, cex_transaction_fee, cex_withdrawal_fee, " +
			"cex_counter_position_fee, dex_offer_id, dex_offer_db_id, dex_offer_taken, dex_btc_release, dex_fees, " +
			"transfer_fiat_to_cex_start_time, transfer_fiat_to_cex_arrival_time, transaction_complete, " +
			"realized_at, total_transaction_pnl, total_transaction_time_elapsed, total_transaction_volatility_in_btc_price, " +
			"premium_over_cex_price_to_break_even_prediction, created_at, updated_at, deleted_at",
	},
	{
		table:   "fiat_tx_push_logs",
		columns: "id, received_at, updated_at, app, amount, currency, sender, status, matched_tx_id, rule_decision",
	},
}

// RoleBootstrapConfig represents a role bootstrap config.
type RoleBootstrapConfig struct {
	// DatabaseName is the database name value for the role bootstrap config.
	DatabaseName string
	// UnifiedAPIPassword is the unified apipassword value for the role bootstrap config.
	UnifiedAPIPassword string
	// MonitorPassword is the monitor password value for the role bootstrap config.
	MonitorPassword string
	// TakerControllerPassword is the taker controller password value for the role bootstrap config.
	TakerControllerPassword string
	// FiatControllerPassword is a fiat-denominated fiat controller password value.
	FiatControllerPassword string
	// GrafanaROPassword is the password for the read-only Grafana datasource
	// role. Optional: when empty the role is skipped entirely, so deploys work
	// before the secret is provisioned.
	GrafanaROPassword string
	// MonitorPublicPassword is the password for the public monitor's
	// restricted read role (dexmonitor-public). Optional like Grafana's.
	MonitorPublicPassword string
}

// EnsureAppRoles ensures the required state exists.
func EnsureAppRoles(admin *DB, cfg RoleBootstrapConfig) error {
	if strings.TrimSpace(cfg.DatabaseName) == "" {
		return fmt.Errorf("bootstrap database name is required")
	}

	roles := []struct {
		name     string
		password string
	}{
		{name: roleUnifiedAPI, password: cfg.UnifiedAPIPassword},
		{name: roleMonitor, password: cfg.MonitorPassword},
		{name: roleTakerController, password: cfg.TakerControllerPassword},
		{name: roleFiatController, password: cfg.FiatControllerPassword},
	}

	for _, role := range roles {
		if strings.TrimSpace(role.password) == "" {
			return fmt.Errorf("bootstrap password missing for role %s", role.name)
		}
		if err := ensureRole(admin, role.name, role.password); err != nil {
			return err
		}
	}

	roleNames := make([]string, 0, len(roles))
	for _, role := range roles {
		roleNames = append(roleNames, role.name)
	}
	roleList := strings.Join(roleNames, ", ")

	statements := []string{
		`REVOKE CREATE ON SCHEMA public FROM PUBLIC`,
		fmt.Sprintf(`GRANT CONNECT ON DATABASE "%s" TO %s`, cfg.DatabaseName, roleList),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, roleList),
		fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %s`, roleUnifiedAPI),
		fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %s`, roleList),
		// Schema creation includes foreign keys to existing tables. PostgreSQL
		// requires REFERENCES separately from the ordinary DML privileges. Route
		// invalidation also installs triggers on shared tables.
		fmt.Sprintf(`GRANT REFERENCES, TRIGGER ON ALL TABLES IN SCHEMA public TO %s`, roleUnifiedAPI),
		fmt.Sprintf(`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %s`, roleList),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s`,
			roleUnifiedAPI, roleList),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public GRANT REFERENCES, TRIGGER ON TABLES TO %s`,
			roleUnifiedAPI, roleUnifiedAPI),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO %s`,
			roleUnifiedAPI, roleList),
	}

	// The broad grant and the narrowing that follows commit together. This runs
	// again on every snapshot cycle, so in separate statements the excess
	// privileges would come back for a moment each time.
	if err := inPrivilegeTx(admin, func(tx *sql.Tx) error {
		for _, stmt := range statements {
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("bootstrap roles/grants with %q: %w", stmt, err)
			}
		}
		return narrowTablePrivileges(tx)
	}); err != nil {
		return err
	}

	// Schema initialization runs as dex_unified_api. Older databases may have
	// been initialized by dex_admin, which leaves enum types owned by the admin
	// role and prevents migrations such as ALTER TYPE ... RENAME VALUE. Transfer
	// ownership of the type that is changed by the schema runner so upgrades do
	// not fail on an otherwise healthy database. On a fresh database the type is
	// not present yet and will be created by the application role.
	if _, err := admin.DB.Exec(`
		DO $$
		BEGIN
			IF to_regtype('trade_direction') IS NOT NULL THEN
				ALTER TYPE trade_direction OWNER TO dex_unified_api;
			END IF;
		END
		$$`); err != nil {
		return fmt.Errorf("ensure trade_direction ownership: %w", err)
	}

	if err := ReconcileReadOnlyRoles(admin, cfg); err != nil {
		return err
	}
	dropRetiredRoles(admin)
	return nil
}

// ReconcileReadOnlyRoles applies the column allowlists to the current schema.
// The migration command defers these grants until the new columns exist.
func ReconcileReadOnlyRoles(admin *DB, cfg RoleBootstrapConfig) error {
	if err := ensureGrafanaRORole(admin, cfg); err != nil {
		return err
	}
	return ensureMonitorPublicRole(admin, cfg)
}

// ReconcileTablePrivileges narrows the broad service grants to what each service
// uses. Call it after migrations as well: a new table starts with the default
// privileges.
func ReconcileTablePrivileges(admin *DB) error {
	return inPrivilegeTx(admin, narrowTablePrivileges)
}

// inPrivilegeTx runs fn in one transaction. The lock keeps the server, snapshot
// and migrate processes from changing the same grants at once, which PostgreSQL
// reports as "tuple concurrently updated".
func inPrivilegeTx(admin *DB, fn func(*sql.Tx) error) error {
	tx, err := admin.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin privilege reconciliation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('dex:bootstrap:privileges', 0))`); err != nil {
		return fmt.Errorf("lock privilege reconciliation: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit privilege reconciliation: %w", err)
	}
	return nil
}

func narrowTablePrivileges(tx *sql.Tx) error {
	if err := narrowTransactionPrivileges(tx); err != nil {
		return err
	}
	return narrowSensitiveTables(tx)
}

// narrowSensitiveTables applies sensitiveTables. REVOKE ALL also clears column
// privileges, so the grants that follow are exact.
func narrowSensitiveTables(tx *sql.Tx) error {
	for _, sensitive := range sensitiveTables {
		var exists bool
		if err := tx.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, "public."+sensitive.table).Scan(&exists); err != nil {
			return fmt.Errorf("check table %s: %w", sensitive.table, err)
		}
		if !exists {
			continue
		}
		for role, privileges := range sensitive.grants {
			if _, err := tx.Exec(fmt.Sprintf(`REVOKE ALL ON public.%s FROM %s`, sensitive.table, role)); err != nil {
				return fmt.Errorf("revoke %s from %s: %w", sensitive.table, role, err)
			}
			if privileges == "" {
				continue
			}
			if _, err := tx.Exec(fmt.Sprintf(`GRANT %s ON public.%s TO %s`, privileges, sensitive.table, role)); err != nil {
				return fmt.Errorf("grant %s to %s: %w", sensitive.table, role, err)
			}
		}
	}
	return nil
}

// narrowTransactionPrivileges narrows write privileges on public.transactions
// once the table exists:
//   - dex_monitor has no direct SQL writes to transactions (it proxies via HTTP),
//     so INSERT/UPDATE/DELETE are revoked.
//   - dex_fiat_controller only transitions pending bids to DexFiatHasArrived
//     with fiat-arrival evidence, so its writes are restricted to the exact four
//     columns it updates (status, status_reason, dex_fiat_arrival, updated_at).
//   - dex_taker_controller retains full lifecycle ownership, and dex_unified_api
//     remains the schema/migration owner.
func narrowTransactionPrivileges(tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRow(`SELECT to_regclass('public.transactions') IS NOT NULL`).Scan(&exists); err != nil {
		return fmt.Errorf("check table transactions: %w", err)
	}
	if !exists {
		return nil
	}
	statements := []string{
		fmt.Sprintf(`REVOKE INSERT, UPDATE, DELETE ON public.transactions FROM %s`, roleMonitor),
		fmt.Sprintf(`REVOKE INSERT, UPDATE, DELETE ON public.transactions FROM %s`, roleFiatController),
		fmt.Sprintf(`GRANT UPDATE (status, status_reason, dex_fiat_arrival, updated_at) ON public.transactions TO %s`, roleFiatController),
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("reconcile transactions privileges with %q: %w", stmt, err)
		}
	}
	return nil
}

// dropRetiredRoles removes the roles in retiredRoles. Anything a retired role
// still owns goes to dex_unified_api first, so DROP OWNED only revokes its
// grants and default privileges and never deletes data. Failure is logged,
// not returned: a leftover unused role must not block startup (for example
// when it still holds grants in another database of the cluster, which
// DROP OWNED cannot reach from this connection).
func dropRetiredRoles(admin *DB) {
	for _, role := range retiredRoles {
		if err := dropRole(admin, role); err != nil {
			slog.Warn("could not drop retired database role; drop it manually", "role", role, "err", err)
		}
	}
}

func dropRole(admin *DB, roleName string) error {
	var exists bool
	if err := admin.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname = $1)`, roleName).Scan(&exists); err != nil {
		return fmt.Errorf("check role %s: %w", roleName, err)
	}
	if !exists {
		return nil
	}
	tx, err := admin.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin drop role %s: %w", roleName, err)
	}
	defer func() { _ = tx.Rollback() }()
	statements := []string{
		fmt.Sprintf(`REASSIGN OWNED BY %s TO %s`, roleName, roleUnifiedAPI),
		fmt.Sprintf(`DROP OWNED BY %s`, roleName),
		fmt.Sprintf(`DROP ROLE IF EXISTS %s`, roleName),
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%q: %w", stmt, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit drop role %s: %w", roleName, err)
	}
	slog.Info("dropped retired database role", "role", roleName)
	return nil
}

// ensureMonitorPublicRole creates/updates the public monitor's read role. It
// is rebuilt from nothing on every reconciliation (REVOKE ALL, then explicit
// grants), so a table added later is never readable by accident, unlike the
// Grafana role's default privileges. Tables that do not exist yet (the first
// bootstrap runs before the schema) are granted on the next reconciliation.
func ensureMonitorPublicRole(admin *DB, cfg RoleBootstrapConfig) error {
	if strings.TrimSpace(cfg.MonitorPublicPassword) == "" {
		return nil
	}
	if err := ensureRole(admin, roleMonitorPublic, cfg.MonitorPublicPassword); err != nil {
		return err
	}

	statements := []string{
		fmt.Sprintf(`GRANT CONNECT ON DATABASE "%s" TO %s`, cfg.DatabaseName, roleMonitorPublic),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, roleMonitorPublic),
		// Also revokes column privileges, so the grants below are exact.
		fmt.Sprintf(`REVOKE ALL ON ALL TABLES IN SCHEMA public FROM %s`, roleMonitorPublic),
		fmt.Sprintf(`REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM %s`, roleMonitorPublic),
	}
	for _, table := range monitorPublicTables {
		if tableExists(admin, table) {
			statements = append(statements, fmt.Sprintf(`GRANT SELECT ON public.%s TO %s`, table, roleMonitorPublic))
		}
	}
	for _, grant := range monitorPublicColumns {
		if tableExists(admin, grant.table) {
			statements = append(statements,
				fmt.Sprintf(`GRANT SELECT (%s) ON public.%s TO %s`, grant.columns, grant.table, roleMonitorPublic))
		}
	}
	for _, stmt := range statements {
		if _, err := admin.DB.Exec(stmt); err != nil {
			return fmt.Errorf("bootstrap public monitor role with %q: %w", stmt, err)
		}
	}
	return nil
}

func tableExists(admin *DB, table string) bool {
	var exists bool
	if err := admin.DB.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, "public."+table).Scan(&exists); err != nil {
		return false
	}
	return exists
}

// ensureGrafanaRORole creates/updates the SELECT-only role Grafana's Postgres
// datasource logs in with. Like ensureMonitorPublicRole, it is rebuilt from
// nothing on every reconciliation (default privileges revoked, REVOKE ALL, then
// explicit table/column grants), so secret/session/PII tables and future tables
// are never exposed to Grafana Viewers or GRAFANA_AGENT_TOKEN holders. Unlike
// the app roles it is optional — skipped while POSTGRES_GRAFANA_RO_PASSWORD is
// unprovisioned.
func ensureGrafanaRORole(admin *DB, cfg RoleBootstrapConfig) error {
	if strings.TrimSpace(cfg.GrafanaROPassword) == "" {
		return nil
	}
	if err := ensureRole(admin, roleGrafanaRO, cfg.GrafanaROPassword); err != nil {
		return err
	}

	statements := []string{
		fmt.Sprintf(`GRANT CONNECT ON DATABASE "%s" TO %s`, cfg.DatabaseName, roleGrafanaRO),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, roleGrafanaRO),
		// Clear the legacy default privilege on existing databases so newly
		// migrated tables are never granted to Grafana automatically.
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public REVOKE SELECT ON TABLES FROM %s`,
			roleUnifiedAPI, roleGrafanaRO),
		// Also revokes column privileges, so the explicit grants below are exact.
		fmt.Sprintf(`REVOKE ALL ON ALL TABLES IN SCHEMA public FROM %s`, roleGrafanaRO),
		fmt.Sprintf(`REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM %s`, roleGrafanaRO),
	}
	for _, table := range grafanaROTables {
		if tableExists(admin, table) {
			statements = append(statements, fmt.Sprintf(`GRANT SELECT ON public.%s TO %s`, table, roleGrafanaRO))
		}
	}
	for _, grant := range grafanaROColumns {
		if tableExists(admin, grant.table) {
			statements = append(statements,
				fmt.Sprintf(`GRANT SELECT (%s) ON public.%s TO %s`, grant.columns, grant.table, roleGrafanaRO))
		}
	}
	for _, stmt := range statements {
		if _, err := admin.DB.Exec(stmt); err != nil {
			return fmt.Errorf("bootstrap grafana read-only role with %q: %w", stmt, err)
		}
	}
	return nil
}

func ensureRole(admin *DB, roleName, password string) error {
	var exists bool
	if err := admin.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname = $1)`, roleName).Scan(&exists); err != nil {
		return fmt.Errorf("check role %s: %w", roleName, err)
	}

	passwordLiteral := quoteLiteral(password)
	if !exists {
		if _, err := admin.DB.Exec(fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD %s`, roleName, passwordLiteral)); err != nil {
			return fmt.Errorf("create role %s: %w", roleName, err)
		}
		return nil
	}

	if _, err := admin.DB.Exec(fmt.Sprintf(`ALTER ROLE %s WITH LOGIN PASSWORD %s`, roleName, passwordLiteral)); err != nil {
		return fmt.Errorf("alter role %s: %w", roleName, err)
	}
	return nil
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
