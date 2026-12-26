// Package testdb provides isolated PostgreSQL schemas for integration tests.
package testdb

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Open binds every pooled connection to its own test schema.
func Open(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("BISQ_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set BISQ_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	config := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}
	root, err := gorm.Open(postgres.Open(dsn), config)
	if err != nil {
		t.Fatal(err)
	}
	rootPool, err := root.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rootPool.Close() })
	// The production financial lock is database-wide, even when each
	// package uses its own schema. Serialize these fixtures before starting
	// workers so go test ./... cannot spuriously defer another package's job.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	guard, err := rootPool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = guard.Close() })
	if _, err := guard.ExecContext(ctx, "SELECT pg_advisory_lock(hashtextextended('dex:test:financial-fixture',0))"); err != nil {
		t.Fatal(err)
	}
	schema := "bisq_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := root.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
	})
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	} else {
		dsn += " search_path=" + schema
	}
	database, err := gorm.Open(postgres.Open(dsn), config)
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := database.DB()
	pool.SetMaxOpenConns(12)
	t.Cleanup(func() { _ = pool.Close() })
	return database
}
