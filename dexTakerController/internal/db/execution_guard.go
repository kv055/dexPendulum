package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SettingPauseNewTrades is the persistent app_settings key that immediately
// blocks new trade admission while keeping settlement and recovery workers active.
const SettingPauseNewTrades = "PAUSE_NEW_TRADES"

// ErrNewTradesPaused is returned when an operator has enabled PAUSE_NEW_TRADES.
var ErrNewTradesPaused = errors.New("new trades are paused (PAUSE_NEW_TRADES=true); existing trades continue settling")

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
	MinProfitMinor, MaxTradeLossCents, MaxDailyLossCents int64
	Enabled                                              bool
	WorkersEnabled                                       bool
	MaxBTC                                               float64
	MaxTrades24h                                         int
}

func (r *TransactionRepository) WithTradeLimits(limits TradeLimits) *TransactionRepository {
	r.limits = limits
	return r
}

// IsNewTradesPaused checks the persistent app_settings switch without
// requiring a container restart. Only an absent setting row (sql.ErrNoRows)
// defaults to unpaused; any database or schema error fails closed so admission
// cannot bypass a pause.
func (r *TransactionRepository) IsNewTradesPaused(ctx context.Context) (bool, error) {
	if r == nil || r.db == nil {
		return true, errors.New("pause switch database unavailable")
	}
	var raw string
	err := r.db.WithContext(ctx).Raw(`SELECT value FROM app_settings WHERE key = ?`, SettingPauseNewTrades).Row().Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("check %s setting: %w", SettingPauseNewTrades, err)
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return true, errors.New("invalid PAUSE_NEW_TRADES value")
	}
}

// SetNewTradesPaused persists the immediate Pause new trades switch in
// app_settings. Existing trades, hedge closes, BTC releases, and recovery
// workers are unaffected.
func (r *TransactionRepository) SetNewTradesPaused(ctx context.Context, paused bool, updatedBy string) error {
	val := "false"
	if paused {
		val = "true"
	}
	return r.db.WithContext(ctx).Exec(`
		INSERT INTO app_settings (key, value, encrypted, updated_by, updated_at)
		VALUES (?, ?, FALSE, ?, CURRENT_TIMESTAMP)
		ON CONFLICT (key) DO UPDATE SET
			value = EXCLUDED.value,
			encrypted = FALSE,
			updated_by = EXCLUDED.updated_by,
			updated_at = CURRENT_TIMESTAMP
	`, SettingPauseNewTrades, val, strings.TrimSpace(updatedBy)).Error
}

// Shared wallet reservations may outlive transaction_complete. Check them
// under the financial lock for both manual operations and new trades.
const reservationSQL = `EXISTS(SELECT FROM bisq_execution_reservations)
 OR EXISTS(SELECT FROM robosats_trade_sessions WHERE reservation_active)
 OR EXISTS(SELECT FROM liquidity_reservations WHERE state='active' AND expires_at>now())
 OR EXISTS(SELECT FROM submarine_swaps WHERE state IN ('funding_pending','funded','refund_pending','needs_review'))`

// BeginTrade serializes the admission check and the insert. An unresolved
// refill continues to reserve the shared pool even after DEX settlement.
func (r *TransactionRepository) BeginTrade(ctx context.Context, btc float64) (func(), error) {
	if !r.limits.Enabled {
		return nil, errors.New("live trade execution disabled")
	}
	if paused, err := r.IsNewTradesPaused(ctx); err != nil {
		return nil, err
	} else if paused {
		return nil, ErrNewTradesPaused
	}
	if !(btc > 0 && btc <= r.limits.MaxBTC) || r.limits.MaxTrades24h <= 0 || r.limits.MinProfitMinor <= 0 || r.limits.MaxTradeLossCents <= 0 || r.limits.MaxDailyLossCents <= 0 {
		return nil, errors.New("trade exceeds configured exposure limits")
	}
	unlock, err := r.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	// Re-check under the execution lock so an operator toggling PAUSE_NEW_TRADES
	// while a trade waits for the lock cannot race into admission.
	if paused, pauseErr := r.IsNewTradesPaused(ctx); pauseErr != nil {
		unlock()
		return nil, pauseErr
	} else if paused {
		unlock()
		return nil, ErrNewTradesPaused
	}
	var counts struct {
		Active, Recent int64
		Reserved       bool
	}
	err = r.db.WithContext(ctx).Raw(`SELECT (` + reservationSQL + `) AS reserved, count(*) FILTER (WHERE transaction_complete IS NOT TRUE OR
 (trade_mode='hedgeless_double_collateral' AND btc_pool_refill_status IS DISTINCT FROM 'restored')) AS active,
 count(*) FILTER (WHERE created_at >= NOW() - INTERVAL '24 hours') AS recent FROM transactions WHERE deleted_at IS NULL`).Scan(&counts).Error
	if err == nil && (counts.Active > 0 || counts.Reserved) {
		err = fmt.Errorf("another trade or refill is unresolved")
	}
	if err == nil {
		err = r.checkLossLimits(ctx)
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

// BeginWalletOperation holds the same session lock as admission through the
// wallet RPC. Checking the lock alone misses reservations between worker ticks.
func (r *TransactionRepository) BeginWalletOperation(ctx context.Context) (func(), error) {
	if r == nil || r.db == nil {
		return nil, errors.New("wallet reservation database unavailable")
	}
	unlock, err := r.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	var busy bool
	err = r.db.WithContext(ctx).Raw(`SELECT
 EXISTS(SELECT FROM transactions WHERE deleted_at IS NULL AND (transaction_complete IS NOT TRUE OR
 (trade_mode='hedgeless_double_collateral' AND btc_pool_refill_status IS DISTINCT FROM 'restored')))
 OR ` + reservationSQL).Row().Scan(&busy)
	if err != nil || busy {
		unlock()
		if err != nil {
			return nil, fmt.Errorf("cannot verify wallet reservations: %w", err)
		}
		return nil, errors.New("wallet reserved by an unresolved trade, refill or swap")
	}
	return unlock, nil
}

// CheckFirstSpend revalidates a queued admission under LockExecution. Its own
// row and reservations are already present, so BeginTrade would reject it.
func (r *TransactionRepository) CheckFirstSpend(ctx context.Context, id uint, btc float64) error {
	if id == 0 || !r.limits.Enabled || !(btc > 0 && btc <= r.limits.MaxBTC) || r.limits.MaxTrades24h < 1 ||
		r.limits.MinProfitMinor < 1 || r.limits.MaxTradeLossCents < 1 || r.limits.MaxDailyLossCents < 1 {
		return errors.New("first spend disabled or outside configured limits")
	}
	var own, other, recent int64
	err := r.db.WithContext(ctx).Raw(`SELECT
 count(*) FILTER (WHERE id = ? AND transaction_complete IS NOT TRUE),
 count(*) FILTER (WHERE id <> ? AND (transaction_complete IS NOT TRUE OR
 (trade_mode='hedgeless_double_collateral' AND btc_pool_refill_status IS DISTINCT FROM 'restored'))),
 count(*) FILTER (WHERE id <> ? AND created_at >= now() - interval '24 hours')
 FROM transactions WHERE deleted_at IS NULL`, id, id, id).Row().Scan(&own, &other, &recent)
	if err != nil {
		return err
	}
	if own != 1 || other != 0 || recent >= int64(r.limits.MaxTrades24h) {
		return errors.New("queued trade no longer eligible for first spend")
	}
	if err := r.checkLossLimits(ctx); err != nil {
		return err
	}
	// Pause can change independently of the execution lock. Read it last,
	// after the potentially slow exposure and settlement queries.
	if paused, err := r.IsNewTradesPaused(ctx); err != nil {
		return err
	} else if paused {
		return ErrNewTradesPaused
	}
	return nil
}
