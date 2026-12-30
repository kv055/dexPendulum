# Database migrations

`db/schema/` is a frozen historical baseline. `db/migrations/` is the only
forward-only path for database changes.

- Name every new migration `YYYYMMDDHHMMSS_description.sql`, using a UTC
  creation timestamp and lowercase snake case for `description`. The timestamp
  must be unique and newer than every existing timestamped migration.
- Never rename, edit, delete, or reuse the filename of a migration that may
  have been deployed. Migration tracking is filename-based.
- Never clear `migration_migrations` or `schema_migrations` outside an
  intentionally discarded development database. Clearing either table causes
  already-applied SQL to run again.
- The numbered migration files are historical compatibility entries from the
  schema squash. Do not add files to `baselineMigrationFiles`; a newly added
  baseline entry is recorded without executing and can silently skip its SQL.
  Repair an old database state with a new, idempotent timestamped migration.
- Never add, edit, delete, rename, or reuse a `db/schema/` file. CI enforces
  this, along with immutability of the migration history. Add a new timestamped
  migration instead.
- `./server migrate` runs the files with goose (`db/schema.go`). Write plain SQL
  without goose annotations: the runner adds them and runs the whole file as one
  transaction with a 5-second lock timeout. Do not write `BEGIN` or `COMMIT`.
  Goose has no table of its own here; the two tables above stay the only history,
  because the previous release reads them after a rollback.
- Only for statements that PostgreSQL refuses inside a transaction, such as
  `CREATE INDEX CONCURRENTLY`, start the file with these two lines:

  ```sql
  -- +goose NO TRANSACTION
  -- +goose Up
  ```

  Goose then runs each statement on its own, split at a semicolon at the end of a
  line. Put `-- +goose StatementBegin` and `-- +goose StatementEnd` around a
  statement that contains such semicolons, for example a `DO` block. A failed
  file stays half applied and runs again from the start, so every statement must
  be safe to repeat: put `DROP INDEX CONCURRENTLY IF EXISTS x;` before
  `CREATE INDEX CONCURRENTLY x`, because a failed build leaves an invalid index.
  The lock timeout does not apply, so keep statements that block reads or writes,
  such as most `ALTER TABLE` forms, in a normal file.
- Run `go test ./db` before deploying a migration change. The test suite
  rejects non-timestamped migration filenames except the explicit historical
  compatibility list.
