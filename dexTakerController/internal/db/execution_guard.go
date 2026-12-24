package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

// All trade workers share a wallet and potentially a net futures position.
// Keep the session lock through receipt persistence, including external calls.
// Queue snapshots must be reloaded after acquisition.
var ErrExecutionBusy = errors.New("financial execution in progress")

func (r *TransactionRepository) tryLock(ctx context.Context, key string) (func(), error) {
	pool, err := r.db.DB()
	if err != nil {
		return nil, err
	}
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, err
	}
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	var locked bool
	if err = conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", key).Scan(&locked); err != nil || !locked {
		if err != nil {
			discard()
		} else {
			err = ErrExecutionBusy
		}
		_ = conn.Close()
		return nil, err
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRowContext(cleanup, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", key).Scan(&unlocked); err != nil || !unlocked {
			discard()
		}
		_ = conn.Close()
	}, nil
}

func (r *TransactionRepository) LockExecution(ctx context.Context) (func(), error) {
	return r.tryLock(ctx, "dex:financial-execution")
}

type ExecutionStore interface {
	LockExecution(context.Context) (func(), error)
	GetTransaction(uint) (*Transaction, error)
}

func WithLockedTrade(ctx context.Context, repo ExecutionStore, snapshot *Transaction, run func(*Transaction) error) error {
	unlock, err := repo.LockExecution(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	tx, err := repo.GetTransaction(snapshot.ID)
	if err != nil {
		return err
	}
	if tx.Status != snapshot.Status {
		return nil
	}
	return run(tx)
}

type TradeLimits struct {
	Enabled        bool
	WorkersEnabled bool
	MaxBTC         float64
	MaxTrades24h   int
}

func (r *TransactionRepository) WithTradeLimits(limits TradeLimits) *TransactionRepository {
	r.limits = limits
	return r
}

// BeginTrade serializes the admission check and the insert. An unresolved
// refill continues to reserve the shared pool even after DEX settlement.
func (r *TransactionRepository) BeginTrade(ctx context.Context, btc float64) (func(), error) {
	if !r.limits.Enabled {
		return nil, errors.New("live trade execution disabled")
	}
	if !(btc > 0 && btc <= r.limits.MaxBTC) || r.limits.MaxTrades24h <= 0 {
		return nil, errors.New("trade exceeds configured exposure limits")
	}
	unlock, err := r.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	var counts struct{ Active, Recent int64 }
	err = r.db.WithContext(ctx).Raw(`SELECT count(*) FILTER (WHERE transaction_complete IS NOT TRUE OR
 (trade_mode='hedgeless_double_collateral' AND btc_pool_refill_status IS DISTINCT FROM 'restored')) AS active,
 count(*) FILTER (WHERE created_at >= NOW() - INTERVAL '24 hours') AS recent FROM transactions WHERE deleted_at IS NULL`).Scan(&counts).Error
	if err == nil && counts.Active > 0 {
		err = fmt.Errorf("another trade or refill is unresolved")
	}
	if err == nil && counts.Recent >= int64(r.limits.MaxTrades24h) {
		err = fmt.Errorf("rolling 24-hour trade limit reached")
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}
