package dbutil

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// LegacyEnsureUnifiedSchema does what the hand-written runner did that built the
// existing databases, without its lock retries. Upgrade and rollback tests run
// it next to the current one, so do not adapt it to later changes. stopAfter ends it
// after that many files, like a stopped deployment; a negative value never
// stops it. It returns the files that it executed.
func LegacyEnsureUnifiedSchema(db *DB, fsys fs.FS, stopAfter int) ([]string, error) {
	var executed []string
	for _, dir := range []string{"schema", "migrations"} {
		table := legacyTable(dir)
		if _, err := db.DB.Exec(`CREATE TABLE IF NOT EXISTS ` + table + ` (
			filename   TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
			return executed, fmt.Errorf("ensure %s table: %w", table, err)
		}
		if dir == "migrations" {
			for _, filename := range baselineMigrationFiles {
				if _, err := db.DB.Exec(`INSERT INTO migration_migrations (filename) VALUES ($1) ON CONFLICT DO NOTHING`, filename); err != nil {
					return executed, fmt.Errorf("initialize migration baseline %s: %w", filename, err)
				}
			}
		}
		applied, err := legacyAppliedFiles(db, table)
		if err != nil {
			return executed, err
		}
		filenames, err := legacyFilenames(fsys, dir)
		if err != nil {
			return executed, err
		}
		for _, filename := range filenames {
			if applied[filename] {
				continue
			}
			if len(executed) == stopAfter {
				return executed, nil
			}
			sqlBytes, err := fs.ReadFile(fsys, path.Join(dir, filename))
			if err != nil {
				return executed, fmt.Errorf("read %s/%s: %w", dir, filename, err)
			}
			if err := legacyApplyFile(db, dir, table, filename, string(sqlBytes)); err != nil {
				return executed, err
			}
			executed = append(executed, dir+"/"+filename)
		}
	}
	return executed, nil
}

// LegacyCheckUnifiedSchema is the startup check of the releases before goose.
func LegacyCheckUnifiedSchema(db *DB, fsys fs.FS) error {
	for _, dir := range []string{"schema", "migrations"} {
		applied, err := legacyAppliedFiles(db, legacyTable(dir))
		if err != nil {
			return err
		}
		filenames, err := legacyFilenames(fsys, dir)
		if err != nil {
			return err
		}
		for _, filename := range filenames {
			if !applied[filename] {
				return fmt.Errorf("unapplied database file: %s/%s", dir, filename)
			}
		}
	}
	return nil
}

func legacyTable(dir string) string {
	if dir == "migrations" {
		return "migration_migrations"
	}
	return "schema_migrations"
}

func legacyFilenames(fsys fs.FS, dir string) ([]string, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("read %s directory: %w", dir, err)
	}
	var filenames []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		filenames = append(filenames, entry.Name())
	}
	sort.Strings(filenames)
	return filenames, nil
}

func legacyApplyFile(db *DB, dir, table, filename, sqlText string) error {
	tx, err := db.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin %s/%s: %w", dir, filename, err)
	}
	defer func() { _ = tx.Rollback() }()

	repair := dir+"/"+filename == legacyVarcharEnumRepairFile
	statements := []string{`SET LOCAL lock_timeout = '5000ms'`, sqlText}
	if repair {
		statements = []string{statements[0], prepareLegacyVarcharEnumRepair, sqlText, finalizeLegacyVarcharEnumRepair}
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("apply %s/%s: %w", dir, filename, err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO `+table+` (filename) VALUES ($1)`, filename); err != nil {
		return fmt.Errorf("record %s/%s: %w", dir, filename, err)
	}
	return tx.Commit()
}

func legacyAppliedFiles(db *DB, table string) (map[string]bool, error) {
	rows, err := db.DB.Query(`SELECT filename FROM ` + table)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", table, err)
	}
	defer rows.Close()
	applied := make(map[string]bool)
	for rows.Next() {
		var filename string
		if err := rows.Scan(&filename); err != nil {
			return nil, err
		}
		applied[filename] = true
	}
	return applied, rows.Err()
}
