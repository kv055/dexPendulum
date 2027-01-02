package dbutil_test

import (
	"context"
	"io/fs"
	"maps"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	dbutil "dexunifiedapi/db"
	"dexunifiedapi/internal/testdb"

	"github.com/pressly/goose/v3/lock"
)

// describeDatabase lists everything the SQL files create, including row counts,
// so that two databases can be compared as text.
func describeDatabase(t *testing.T, db *dbutil.DB) string {
	t.Helper()
	var dump string
	if err := db.DB.QueryRow(`
WITH rel AS (
	SELECT oid, relname, relkind, reloptions FROM pg_class
	WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p', 'v', 'm', 'S')
)
SELECT string_agg(line, E'\n' ORDER BY line) FROM (
	SELECT format('relation %s %s %s', relname, relkind, reloptions) AS line FROM rel
	UNION ALL SELECT format('column %s.%s #%s %s notnull=%s default=%s identity=%s generated=%s collation=%s',
		relname, attname, attnum, format_type(atttypid, atttypmod), attnotnull,
		pg_get_expr(adbin, adrelid), attidentity, attgenerated, attcollation)
	FROM rel JOIN pg_attribute ON attrelid = rel.oid LEFT JOIN pg_attrdef ON adrelid = rel.oid AND adnum = attnum
	WHERE attnum > 0 AND NOT attisdropped
	UNION ALL SELECT format('constraint %s.%s valid=%s %s', conrelid::regclass, conname, convalidated, pg_get_constraintdef(oid))
	FROM pg_constraint WHERE connamespace = 'public'::regnamespace
	UNION ALL SELECT format('index valid=%s %s', indisvalid, pg_get_indexdef(indexrelid))
	FROM rel JOIN pg_index ON indrelid = rel.oid
	UNION ALL SELECT format('trigger enabled=%s %s', tgenabled, pg_get_triggerdef(pg_trigger.oid))
	FROM rel JOIN pg_trigger ON tgrelid = rel.oid WHERE NOT tgisinternal
	UNION ALL SELECT 'function ' || pg_get_functiondef(oid)
	FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND prokind IN ('f', 'p')
	UNION ALL SELECT format('enum %s %s %s', enumtypid::regtype, enumsortorder, enumlabel) FROM pg_enum
	UNION ALL SELECT format('view %s %s', relname, pg_get_viewdef(oid)) FROM rel WHERE relkind IN ('v', 'm')
	UNION ALL SELECT format('comment %s.%s %s', objoid::regclass, objsubid, description)
	FROM rel JOIN pg_description ON objoid = rel.oid AND classoid = 'pg_class'::regclass
	UNION ALL SELECT format('rows %s %s', relname,
		(xpath('/row/n/text()', query_to_xml(format('SELECT count(*) AS n FROM %I', relname), false, true, '')))[1])
	FROM rel WHERE relkind IN ('r', 'p')
) AS lines`).Scan(&dump); err != nil {
		t.Fatalf("describe database: %v", err)
	}
	return dump
}

// readHistory maps every recorded file to the time it was applied. A database
// that stopped inside the schema has no migration_migrations table yet.
func readHistory(t *testing.T, db *dbutil.DB) map[string]time.Time {
	t.Helper()
	history := map[string]time.Time{}
	for dir, table := range map[string]string{"schema/": "schema_migrations", "migrations/": "migration_migrations"} {
		var exists bool
		if err := db.QueryRow(`SELECT to_regclass(?) IS NOT NULL`, table).Scan(&exists); err != nil {
			t.Fatalf("look up %s: %v", table, err)
		}
		if !exists {
			continue
		}
		rows, err := db.Query(`SELECT filename, applied_at FROM ` + table)
		if err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		defer rows.Close()
		for rows.Next() {
			var filename string
			var appliedAt time.Time
			if err := rows.Scan(&filename, &appliedAt); err != nil {
				t.Fatalf("scan %s: %v", table, err)
			}
			history[dir+filename] = appliedAt
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate %s: %v", table, err)
		}
	}
	return history
}

func requireSameDatabase(t *testing.T, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(gotLines), len(wantLines)) {
		if gotLines[i] != wantLines[i] {
			t.Fatalf("databases differ at line %d:\n got: %s\nwant: %s", i+1, gotLines[i], wantLines[i])
		}
	}
	t.Fatalf("databases differ in length: got %d lines, want %d", len(gotLines), len(wantLines))
}

func legacyInstall(t *testing.T, stopAfter int) *dbutil.DB {
	t.Helper()
	db := testdb.OpenUninitialized(t)
	if _, err := dbutil.LegacyEnsureUnifiedSchema(db, dbutil.SchemaFiles, stopAfter); err != nil {
		t.Fatalf("install with the previous runner: %v", err)
	}
	return db
}

func addFiles(extra fstest.MapFS) fs.FS {
	files := fstest.MapFS{}
	for _, pattern := range []string{"schema/*.sql", "migrations/*.sql"} {
		names, _ := fs.Glob(dbutil.SchemaFiles, pattern)
		for _, name := range names {
			data, _ := fs.ReadFile(dbutil.SchemaFiles, name)
			files[name] = &fstest.MapFile{Data: data}
		}
	}
	maps.Copy(files, extra)
	return files
}

func applyTestFiles(db *dbutil.DB, files fs.FS) error {
	return dbutil.ApplyFilesWithLockRetry(db, files, time.Second, 2, 10*time.Millisecond)
}

// A database that the previous runner built, completely or up to any file, must
// end up like a new one, and no file it recorded may run again.
func TestUpgradeFromPreviousRunner(t *testing.T) {
	previous := testdb.OpenUninitialized(t)
	executed, err := dbutil.LegacyEnsureUnifiedSchema(previous, dbutil.SchemaFiles, -1)
	if err != nil {
		t.Fatalf("install with the previous runner: %v", err)
	}
	want, total := describeDatabase(t, previous), len(readHistory(t, previous))

	t.Run("fresh install is identical", func(t *testing.T) {
		fresh := testdb.OpenUninitialized(t)
		if err := dbutil.EnsureUnifiedSchema(fresh); err != nil {
			t.Fatal(err)
		}
		requireSameDatabase(t, describeDatabase(t, fresh), want)
	})

	schemaCount := countSchemaFiles(t)
	for name, stopAfter := range map[string]int{
		"complete":                -1,
		"nothing applied":         0,
		"inside the schema":       7,
		"before the migrations":   schemaCount,
		"inside the migrations":   schemaCount + 9,
		"last migration missing":  len(executed) - 1,
		"baseline partly written": schemaCount,
	} {
		t.Run(name, func(t *testing.T) {
			db := legacyInstall(t, stopAfter)
			if name == "baseline partly written" {
				if _, err := db.Exec(`DELETE FROM migration_migrations WHERE filename NOT LIKE '28%'`); err != nil {
					t.Fatal(err)
				}
			}
			before := readHistory(t, db)
			for range 2 { // the second run must change nothing
				if err := dbutil.EnsureUnifiedSchema(db); err != nil {
					t.Fatal(err)
				}
				after := readHistory(t, db)
				for file, appliedAt := range before {
					if !after[file].Equal(appliedAt) {
						t.Errorf("%s was recorded at %s, now %s", file, appliedAt, after[file])
					}
				}
				if len(after) != total {
					t.Errorf("history has %d files, want %d", len(after), total)
				}
				before = after
			}
			requireSameDatabase(t, describeDatabase(t, db), want)
		})
	}
}

// After a rollback the previous binary must accept the database, although it
// has a newer migration, and its runner must find nothing to do.
func TestRollbackToPreviousRunner(t *testing.T) {
	db := testdb.OpenUninitialized(t)
	if err := applyTestFiles(db, addFiles(fstest.MapFS{
		"migrations/20990101000000_newer.sql": {Data: []byte(`CREATE TABLE newer (id INTEGER)`)},
	})); err != nil {
		t.Fatal(err)
	}
	schema, history := describeDatabase(t, db), readHistory(t, db)

	if err := dbutil.LegacyCheckUnifiedSchema(db, dbutil.SchemaFiles); err != nil {
		t.Fatalf("previous binary rejects the database: %v", err)
	}
	executed, err := dbutil.LegacyEnsureUnifiedSchema(db, dbutil.SchemaFiles, -1)
	if err != nil || len(executed) != 0 {
		t.Fatalf("previous runner executed %v, err = %v", executed, err)
	}
	requireSameDatabase(t, describeDatabase(t, db), schema)
	if !maps.EqualFunc(history, readHistory(t, db), time.Time.Equal) {
		t.Fatal("previous runner changed the history")
	}
}

func TestConcurrentMigrators(t *testing.T) {
	db := testdb.OpenUninitialized(t)
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- dbutil.EnsureUnifiedSchema(db) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Errorf("concurrent migrator: %v", err)
		}
	}
	requireSameDatabase(t, describeDatabase(t, db), describeDatabase(t, legacyInstall(t, -1)))
}

func TestMigratorWaitsForAdvisoryLock(t *testing.T) {
	db := testdb.OpenUninitialized(t)
	ctx := context.Background()
	other, err := db.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lock.DefaultLockID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- applyTestFiles(db, fstest.MapFS{"migrations/20990101000000_probe.sql": {Data: []byte(`CREATE TABLE probe (id INTEGER)`)}})
	}()
	select {
	case err := <-done:
		t.Fatalf("migrator did not wait for the other one: %v", err)
	case <-time.After(1500 * time.Millisecond): // longer than one lock poll
	}
	if _, err := other.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, lock.DefaultLockID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestFailingMigrationLeavesNoTrace(t *testing.T) {
	db := testdb.OpenUninitialized(t)
	const broken = "migrations/20990102000000_broken.sql"
	files := fstest.MapFS{
		"migrations/20990101000000_first.sql": {Data: []byte(`CREATE TABLE first (id INTEGER)`)},
		broken:                                {Data: []byte("CREATE TABLE broken (id INTEGER);\nSELECT 1/0;")},
		"migrations/20990103000000_last.sql":  {Data: []byte(`CREATE TABLE last (id INTEGER)`)},
	}
	state := func() (tables string, recorded, locks int) {
		t.Helper()
		if err := db.QueryRow(`SELECT
			(SELECT coalesce(string_agg(relname, ',' ORDER BY relname), '') FROM pg_class WHERE relname IN ('first', 'broken', 'last')),
			(SELECT count(*) FROM migration_migrations WHERE filename LIKE '2099%'),
			(SELECT count(*) FROM pg_locks WHERE locktype = 'advisory')`).Scan(&tables, &recorded, &locks); err != nil {
			t.Fatal(err)
		}
		return tables, recorded, locks
	}

	err := applyTestFiles(db, files)
	if err == nil || !strings.Contains(err.Error(), broken) || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("error = %v, want the failing file and its cause", err)
	}
	if tables, recorded, locks := state(); tables != "first" || recorded != 1 || locks != 0 {
		t.Fatalf("after the failure: tables=%s recorded=%d advisory locks=%d", tables, recorded, locks)
	}

	files[broken] = &fstest.MapFile{Data: []byte(`CREATE TABLE broken (id INTEGER)`)}
	if err := applyTestFiles(db, files); err != nil {
		t.Fatal(err)
	}
	if tables, recorded, _ := state(); tables != "broken,first,last" || recorded != 3 {
		t.Fatalf("after the fix: tables=%s recorded=%d", tables, recorded)
	}

	// Annotations without NO TRANSACTION would skip the lock timeout.
	files["migrations/20990104000000_annotated.sql"] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE annotated (id INTEGER);")}
	if err := applyTestFiles(db, files); err == nil || !strings.Contains(err.Error(), "annotated.sql") {
		t.Fatalf("annotated file error = %v", err)
	}
}

// CREATE INDEX CONCURRENTLY fails inside a transaction. When it fails halfway it
// leaves an invalid index, so the file must be safe to run again.
func TestNoTransactionMigration(t *testing.T) {
	db := testdb.OpenUninitialized(t)
	if _, err := db.Exec(`CREATE TABLE probe (id INTEGER); INSERT INTO probe VALUES (1), (1)`); err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{"migrations/20990101000000_probe_index.sql": {Data: []byte(`-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS idx_probe;
CREATE UNIQUE INDEX CONCURRENTLY idx_probe ON probe (id);

-- compat: backward-compatible
-- rollback: old code does not notice the index
`)}}
	state := func() (recorded int, valid bool) {
		t.Helper()
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM migration_migrations WHERE filename LIKE '2099%'),
			(SELECT indisvalid FROM pg_index WHERE indexrelid = 'idx_probe'::regclass)`).Scan(&recorded, &valid); err != nil {
			t.Fatal(err)
		}
		return recorded, valid
	}

	if err := applyTestFiles(db, files); err == nil {
		t.Fatal("unique index on duplicate rows was accepted")
	}
	if recorded, valid := state(); recorded != 0 || valid {
		t.Fatalf("failed file: recorded=%d valid=%t", recorded, valid)
	}
	if _, err := db.Exec(`TRUNCATE probe`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := applyTestFiles(db, files); err != nil {
			t.Fatal(err)
		}
		if recorded, valid := state(); recorded != 1 || !valid {
			t.Fatalf("applied file: recorded=%d valid=%t", recorded, valid)
		}
	}
}
