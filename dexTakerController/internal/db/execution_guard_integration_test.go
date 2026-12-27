package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestExecutionGuardPostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()
	limits := TradeLimits{Enabled: true, MinProfitMinor: 1, MaxTradeLossCents: 100, MaxDailyLossCents: 200, MaxBTC: .001, MaxTrades24h: 1}
	other := NewTransactionRepository(database).WithTradeLimits(limits)
	reject := func(r *TransactionRepository, amount float64) {
		t.Helper()
		if release, err := r.BeginTrade(ctx, amount); err == nil {
			release()
			t.Fatal("unexpected admission")
		}
	}
	reject(repo, .001)
	setupReservationTables(t, repo)
	repo.WithTradeLimits(limits)
	reject(repo, .00100001)
	unlock, err := repo.BeginTrade(ctx, .001)
	if err != nil {
		t.Fatal(err)
	}
	if release, err := other.BeginTrade(ctx, .001); !errors.Is(err, ErrExecutionBusy) {
		if release != nil {
			release()
		}
		unlock()
		t.Fatalf("concurrent admission: %v", err)
	}
	tx := Transaction{Status: StatusCexCryptoWithdrawalArrived, Dex: DexHodlHodl, TradeMode: "hedgefull_single_collateral", CreatedAt: time.Now()}
	err = repo.CreateTransaction(&tx)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	reject(other, .001)
	snapshots := []Transaction{tx, tx}
	calls := 0
	send := func(row *Transaction) error {
		calls++
		if e := WithLockedTrade(ctx, other, &snapshots[1], func(*Transaction) error { t.Fatal("overlapping operation"); return nil }); !errors.Is(e, ErrExecutionBusy) {
			t.Fatalf("second worker: %v", e)
		}
		row.SetStatus(StatusDexPositionTaken, "")
		return repo.UpdateTransaction(row)
	}
	for i := range snapshots {
		if err := WithLockedTrade(ctx, repo, &snapshots[i], send); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("stale worker sent again: %d", calls)
	}
	if err := database.Model(&tx).Update("transaction_complete", true).Error; err != nil {
		t.Fatal(err)
	}
	reject(other, .001)
	if err := database.Model(&tx).Update("created_at", time.Now().Add(-25*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	unlock, err = other.BeginTrade(ctx, .001)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
