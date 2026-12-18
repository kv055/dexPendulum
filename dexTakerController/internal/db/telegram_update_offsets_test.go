package db

import (
	"context"
	"os"
	"testing"
)

// TestTelegramUpdateOffsetRoundTrip runs against a real Postgres when
// DEXTAKER_TEST_DB is set.
func TestTelegramUpdateOffsetRoundTrip(t *testing.T) {
	dsn := os.Getenv("DEXTAKER_TEST_DB")
	if dsn == "" {
		t.Skip("set DEXTAKER_TEST_DB to run the Postgres integration test")
	}
	gormDB, err := InitDB(dsn)
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	defer Close(gormDB)
	ctx := context.Background()
	if err := gormDB.Exec(`
CREATE TABLE IF NOT EXISTS telegram_update_offsets (
    bot_id BIGINT PRIMARY KEY,
    next_offset BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
)`).Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	gormDB.Exec(`DELETE FROM telegram_update_offsets WHERE bot_id = 991`)

	repo := NewTelegramUpdateOffsetRepository(gormDB)
	if _, found, err := repo.LoadOffset(ctx, 991); err != nil || found {
		t.Fatalf("fresh bot: found=%v err=%v", found, err)
	}
	for _, want := range []int64{5, 9} {
		if err := repo.SaveOffset(ctx, 991, want); err != nil {
			t.Fatalf("save: %v", err)
		}
		got, found, err := repo.LoadOffset(ctx, 991)
		if err != nil || !found || got != want {
			t.Fatalf("load = %d found=%v err=%v, want %d", got, found, err, want)
		}
	}
}
