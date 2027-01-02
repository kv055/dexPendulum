package dbutil

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/pressly/goose/v3/lock"
)

//go:embed schema/*.sql migrations/*.sql
var schemaFiles embed.FS

// migrationLockRetry bounds how long one migration waits for table locks.
// Migrations run while the previous release still serves traffic, and
// PostgreSQL queues every later query on a table behind a waiting exclusive
// lock request, so a long wait would stall the live release.
type migrationLockRetry struct {
	timeout  time.Duration
	attempts int
	delay    time.Duration
}

var defaultMigrationLockRetry = migrationLockRetry{
	timeout:  5 * time.Second,
	attempts: 10,
	delay:    2 * time.Second,
}

var baselineMigrationFiles = []string{
	"28_transactional_liquidity_target_direction.sql",
	"29_lsp_channel_config.sql",
	"30_submarine_swaps.sql",
	"31_dex_taken_funding_review.sql",
	"32_submarine_swap_reservation_id.sql",
	"33_authoritative_snapshot_routing.sql",
	"33_cex_provider_fees.sql",
	"34_payment_method_chat_template_directions.sql",
	"34_transactional_liquidity_lightning_source.sql",
	"35_cex_provider_fee_units.sql",
}

// CheckUnifiedSchema verifies this binary's schema history without applying DDL.
// Additional recorded migrations are allowed so an older binary can roll back
// onto a database with newer, backward-compatible migrations.
func CheckUnifiedSchema(db *DB) error {
	applied, err := appliedFiles(context.Background(), db.DB)
	if err != nil {
		return err
	}
	for _, file := range sqlFiles(schemaFiles) {
		if !applied[file] {
			return fmt.Errorf("unapplied database file: %s", file)
		}
	}
	return nil
}

// EnsureUnifiedSchema applies the base schema and the forward-only migrations
// at most once.
func EnsureUnifiedSchema(db *DB) error {
	return applyFiles(db, schemaFiles, defaultMigrationLockRetry)
}

// applyFiles runs every file that is not in the history yet through goose, each
// in its own transaction together with its history row.
func applyFiles(db *DB, fsys fs.FS, retry migrationLockRetry) error {
	var files history
	sources := fstest.MapFS{} // plain in-memory files; nothing test-specific
	for _, file := range sqlFiles(fsys) {
		if slices.Contains(baselineMigrationFiles, strings.TrimPrefix(file, "migrations/")) {
			continue
		}
		sqlText, err := fs.ReadFile(fsys, file)
		if err != nil {
			return fmt.Errorf("read %s: %w", file, err)
		}
		files = append(files, file)
		sources[fmt.Sprintf("%d_%s", len(files), path.Base(file))] = &fstest.MapFile{
			Data: []byte(gooseSource(file, string(sqlText), retry.timeout)),
		}
	}
	// Wait up to 5 minutes for another migrator. The deploy script stops this
	// command after 15, so a stuck lock is reported and not just cut off.
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, 300))
	if err != nil {
		return fmt.Errorf("create migration lock: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectCustom, db.DB, sources,
		goose.WithStore(files), goose.WithSessionLocker(locker), goose.WithAllowOutofOrder(true))
	if err != nil {
		return fmt.Errorf("load database files: %w", err)
	}

	for attempt := 1; ; attempt++ {
		_, err := provider.Up(context.Background())
		var partial *goose.PartialError
		if !errors.As(err, &partial) {
			return err
		}
		if len(partial.Applied) > 0 {
			attempt = 1 // an earlier file used the previous attempts
		}
		file := files[partial.Failed.Source.Version-1]
		if attempt >= retry.attempts || !isLockConflict(partial.Err) {
			return fmt.Errorf("apply %s: %w", file, partial.Err)
		}
		slog.Warn("database migration lock conflict; retrying",
			"file", file, "attempt", attempt, "attempts", retry.attempts, "err", partial.Err)
		time.Sleep(retry.delay)
	}
}

// sqlFiles lists the SQL files in the order they run: the whole schema, then
// the migrations, each sorted by name. Glob fails only on a malformed pattern.
func sqlFiles(fsys fs.FS) []string {
	schema, _ := fs.Glob(fsys, "schema/*.sql")
	migrations, _ := fs.Glob(fsys, "migrations/*.sql")
	return append(schema, migrations...)
}

var noTransaction = regexp.MustCompile(`(?im)^--\s*\+goose\s+NO TRANSACTION\s*$`)

// gooseSource adds the goose annotations that the SQL files do not have, so
// that goose runs each file as one unit. A NO TRANSACTION file brings its own
// annotations and is passed on unchanged.
func gooseSource(file, sqlText string, lockTimeout time.Duration) string {
	if noTransaction.MatchString(sqlText) {
		return sqlText
	}
	if file == legacyVarcharEnumRepairFile {
		sqlText = prepareLegacyVarcharEnumRepair + sqlText + finalizeLegacyVarcharEnumRepair
	}
	return fmt.Sprintf("-- +goose Up\n-- +goose StatementBegin\nSET LOCAL lock_timeout = '%dms';\n%s\n-- +goose StatementEnd\n",
		lockTimeout.Milliseconds(), sqlText)
}

// history is a goose store on schema_migrations and migration_migrations, the
// tables that every earlier release reads and writes. They stay the only record
// of applied files, so an existing database needs no conversion and an older
// binary keeps working after a rollback. Both tables are keyed by file name;
// goose version v is just files[v-1] of this run and is never stored.
type history []string

func (history) Tablename() string { return "migration_migrations" }

// CreateVersionTable runs once per applyFiles call because GetMigration never
// finds version 0. The historical migrations predate the runner and are only
// recorded, because db/schema already contains their effects.
func (history) CreateVersionTable(ctx context.Context, db database.DBTxConn) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			filename   TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE TABLE IF NOT EXISTS migration_migrations (
			filename   TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("ensure migration history tables: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO migration_migrations (filename)
		SELECT unnest($1::text[]) ON CONFLICT DO NOTHING`, baselineMigrationFiles); err != nil {
		return fmt.Errorf("initialize migration baseline: %w", err)
	}
	return nil
}

func (files history) Insert(ctx context.Context, db database.DBTxConn, req database.InsertRequest) error {
	if req.Version == 0 {
		return nil // goose's marker for a new version table
	}
	dir, name := path.Split(files[req.Version-1])
	table := "migration_migrations"
	if dir == "schema/" {
		table = "schema_migrations"
	}
	_, err := db.ExecContext(ctx, `INSERT INTO `+table+` (filename) VALUES ($1)`, name)
	return err
}

func (files history) ListMigrations(ctx context.Context, db database.DBTxConn) ([]*database.ListMigrationsResult, error) {
	applied, err := appliedFiles(ctx, db)
	if err != nil {
		return nil, err
	}
	results := []*database.ListMigrationsResult{{Version: 0, IsApplied: true}}
	for i, file := range files {
		if applied[file] {
			results = append(results, &database.ListMigrationsResult{Version: int64(i + 1), IsApplied: true})
		}
	}
	slices.Reverse(results) // goose expects the latest version first
	return results, nil
}

func (files history) GetLatestVersion(ctx context.Context, db database.DBTxConn) (int64, error) {
	results, err := files.ListMigrations(ctx, db)
	if err != nil {
		return 0, err
	}
	return results[0].Version, nil
}

func (history) GetMigration(context.Context, database.DBTxConn, int64) (*database.GetMigrationResult, error) {
	return nil, database.ErrVersionNotFound
}

// Delete belongs to down migrations, which do not exist here.
func (history) Delete(context.Context, database.DBTxConn, int64) error {
	return database.ErrNotImplemented
}

func appliedFiles(ctx context.Context, db database.DBTxConn) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT 'schema/' || filename FROM schema_migrations
		UNION ALL SELECT 'migrations/' || filename FROM migration_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read migration history: %w", err)
	}
	defer rows.Close()

	applied := make(map[string]bool)
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return nil, fmt.Errorf("scan migration history: %w", err)
		}
		applied[file] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate migration history: %w", err)
	}
	return applied, nil
}

// isLockConflict reports a lock_timeout expiry or a deadlock abort. PostgreSQL
// rolls back the whole transaction in both cases, so the file can be retried.
func isLockConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01")
}

const legacyVarcharEnumRepairFile = "migrations/20260830153000_repair_legacy_varchar_enums.sql"

// prepareLegacyVarcharEnumRepair runs in the same transaction as the immutable
// varchar-to-enum repair. Prod still stores display-case leftovers such as
// RoboSats; the SQL file only accepts exact enum labels, so fold case-only
// aliases onto those labels first. Also drop the bpchar EUR default on ohlc
// that PostgreSQL cannot coerce during the type change.
const prepareLegacyVarcharEnumRepair = `
ALTER TABLE IF EXISTS ohlc ALTER COLUMN fiat_currency DROP DEFAULT;

-- Legacy installations constrained this text column to display labels
-- (RoboSats/Bisq2). Remove that constraint before folding the values to
-- canonical enum labels; it is restored after the type conversion below.
ALTER TABLE IF EXISTS payment_method_chat_templates
    DROP CONSTRAINT IF EXISTS payment_method_chat_templates_exchange_allowed_check;

DO $$
DECLARE
    rec RECORD;
    current_type OID;
    target_type OID;
	conflicting_keys TEXT;
BEGIN
    IF to_regtype('dex_provider') IS NULL THEN
        RETURN;
    END IF;

	-- A legacy display label and its canonical equivalent can coexist under a
	-- case-sensitive unique constraint. Do not silently choose which template
	-- survives normalization.
	IF to_regclass('payment_method_chat_templates') IS NOT NULL
	   AND EXISTS (
	       SELECT 1 FROM pg_attribute
	       WHERE attrelid = 'payment_method_chat_templates'::regclass
	         AND attname = 'payment_method_id' AND attnum > 0 AND NOT attisdropped
	   )
	   AND EXISTS (
	       SELECT 1 FROM pg_attribute
	       WHERE attrelid = 'payment_method_chat_templates'::regclass
	         AND attname = 'trade_direction' AND attnum > 0 AND NOT attisdropped
	   ) THEN
	    SELECT string_agg(format('%s/%s/%s', exchange_key, payment_method_id, trade_direction), ', ')
	    INTO conflicting_keys
	    FROM (
	        SELECT lower(trim(exchange::text)) AS exchange_key, payment_method_id, trade_direction
	        FROM payment_method_chat_templates
	        GROUP BY lower(trim(exchange::text)), payment_method_id, trade_direction
	        HAVING count(*) > 1
	    ) conflicts;
	    IF conflicting_keys IS NOT NULL THEN
	        RAISE EXCEPTION 'cannot normalize payment_method_chat_templates.exchange: conflicting template keys: %',
	            conflicting_keys;
	    END IF;
	END IF;

    FOR rec IN
        SELECT * FROM (VALUES
            ('offers', 'exchange'),
            ('snapshots', 'exchange'),
            ('transactions', 'dex'),
            ('payment_method_chat_templates', 'exchange')
        ) AS t(table_name, column_name)
    LOOP
        IF to_regclass(format('%I', rec.table_name)) IS NULL THEN
            CONTINUE;
        END IF;

        SELECT a.atttypid
        INTO current_type
        FROM pg_attribute a
        WHERE a.attrelid = rec.table_name::regclass
          AND a.attname = rec.column_name
          AND a.attnum > 0
          AND NOT a.attisdropped;

        IF current_type IS NULL THEN
            CONTINUE;
        END IF;

        target_type := 'dex_provider'::regtype;
        IF current_type = target_type THEN
            CONTINUE;
        END IF;

        EXECUTE format(
            'UPDATE %I SET %I = lower(trim(%I::text))
             WHERE %I IS NOT NULL
               AND lower(trim(%I::text)) IN (
                   SELECT enumlabel FROM pg_enum WHERE enumtypid = %L::regtype
               )
               AND trim(%I::text) NOT IN (
                   SELECT enumlabel FROM pg_enum WHERE enumtypid = %L::regtype
               )',
            rec.table_name, rec.column_name, rec.column_name,
            rec.column_name, rec.column_name, 'dex_provider',
            rec.column_name, 'dex_provider'
        );
    END LOOP;
END $$;
`

const finalizeLegacyVarcharEnumRepair = `
ALTER TABLE IF EXISTS ohlc ALTER COLUMN fiat_currency SET DEFAULT 'EUR'::fiat_currency;

ALTER TABLE IF EXISTS payment_method_chat_templates
    ADD CONSTRAINT payment_method_chat_templates_exchange_allowed_check
    CHECK (exchange IN ('robosats', 'bisq2'));
`
