package dbutil

import (
	"io/fs"
	"time"
)

// SchemaFiles are the embedded SQL files of this build.
var SchemaFiles fs.FS = schemaFiles

// ApplyFilesWithLockRetry runs applyFiles with a short lock policy so tests do
// not wait for the production timeouts.
func ApplyFilesWithLockRetry(db *DB, fsys fs.FS, timeout time.Duration, attempts int, delay time.Duration) error {
	return applyFiles(db, fsys, migrationLockRetry{
		timeout:  timeout,
		attempts: attempts,
		delay:    delay,
	})
}
