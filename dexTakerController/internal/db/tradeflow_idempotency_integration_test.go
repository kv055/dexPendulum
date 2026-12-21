package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// TestTradeflowIdempotencyPostgres proves the general tradeflow key gate is
// atomic: exactly one concurrent claimant wins, the winner binds once, and a
// retried key returns the owning transaction instead of trading again.
func TestTradeflowIdempotencyPostgres(t *testing.T) {
	dsn := os.Getenv("IDEMPOTENCY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set IDEMPOTENCY_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	root, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	rootPool, _ := root.DB()
	defer rootPool.Close()
	schema := "idem_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := root.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	defer root.Exec("DROP SCHEMA " + schema + " CASCADE")
	gdb, err := gorm.Open(postgres.Open(dsn+" search_path="+schema), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := gdb.DB()
	defer pool.Close()
	pool.SetMaxOpenConns(16)
	for _, sql := range []string{
		`CREATE TABLE offers(id BIGSERIAL PRIMARY KEY,exchange TEXT,offer_id TEXT)`,
		`CREATE TABLE api_keys(id BIGINT PRIMARY KEY)`,
	} {
		if err := gdb.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	dir := os.Getenv("IDEMPOTENCY_TEST_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../dexUnifiedApi/db/migrations"
	}
	for _, name := range []string{"../schema/00_types.sql", "../schema/18_transactions.sql", "20260829210000_transaction_status_contract.sql", "20260916100000_robosats_execution_state.sql", "20261221130000_tradeflow_idempotency_keys.sql"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := gdb.Exec(string(raw)).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo := NewTransactionRepository(gdb)
	ctx := context.Background()
	tx := &Transaction{Direction: "bid", Status: StatusCexTradeflowStarted, DexOfferID: "offer-1", FiatAmount: 500, FiatCurrency: "EUR", Cex: CexBinance, Dex: DexHodlHodl, TradeMode: "hedgefull_single_collateral", HubAddress: "bc1qtest"}
	if err := repo.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}

	tx.SetStatus(StatusCexTradeflowNeedsReview, "spot outcome unknown")
	if err := repo.UpdateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.GetTransaction(tx.ID)
	if err != nil || saved.Status != StatusCexTradeflowNeedsReview {
		t.Fatalf("persist review: %+v %v", saved, err)
	}

	const racers = 12
	var wg sync.WaitGroup
	won, errs := make(chan bool, racers), make(chan error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, claimed, err := repo.ClaimTradeflowIdempotencyKey(ctx, "race-key")
			won <- claimed
			errs <- err
		}()
	}
	wg.Wait()
	close(won)
	close(errs)
	winners := 0
	for claimed := range won {
		if claimed {
			winners++
		}
	}
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("claim winners = %d, want exactly 1", winners)
	}

	// The losers see the key as claimed-but-unbound until the winner binds.
	if existing, claimed, err := repo.ClaimTradeflowIdempotencyKey(ctx, "race-key"); err != nil || claimed || existing != 0 {
		t.Fatalf("re-claim = (%d, %v, %v), want (0, false, nil)", existing, claimed, err)
	}
	if err := repo.BindTradeflowIdempotencyKey(ctx, "race-key", tx.ID, ""); err != nil {
		t.Fatal(err)
	}
	// Binding is idempotent for the same trade and a conflict for another.
	if err := repo.BindTradeflowIdempotencyKey(ctx, "race-key", tx.ID, ""); err != nil {
		t.Fatalf("re-bind same trade: %v", err)
	}
	if err := repo.BindTradeflowIdempotencyKey(ctx, "race-key", tx.ID+1000, ""); err == nil {
		t.Fatal("bind to another trade succeeded")
	}
	if existing, claimed, err := repo.ClaimTradeflowIdempotencyKey(ctx, "race-key"); err != nil || claimed || existing != tx.ID {
		t.Fatalf("re-claim = (%d, %v, %v), want (%d, false, nil)", existing, claimed, err, tx.ID)
	}

	// Unbound claims are released after pre-binding failures; bound keys stick.
	if _, claimed, err := repo.ClaimTradeflowIdempotencyKey(ctx, "scratch-key"); err != nil || !claimed {
		t.Fatalf("scratch claim = (%v, %v)", claimed, err)
	}
	if err := repo.ReleaseTradeflowIdempotencyKey(ctx, "scratch-key"); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := repo.ClaimTradeflowIdempotencyKey(ctx, "scratch-key"); err != nil || !claimed {
		t.Fatalf("re-claim after release = (%v, %v), want a fresh win", claimed, err)
	}
	if err := repo.ReleaseTradeflowIdempotencyKey(ctx, "race-key"); err != nil {
		t.Fatal(err)
	}
	if existing, claimed, err := repo.ClaimTradeflowIdempotencyKey(ctx, "race-key"); err != nil || claimed || existing != tx.ID {
		t.Fatalf("bound key released: (%d, %v, %v)", existing, claimed, err)
	}
}
