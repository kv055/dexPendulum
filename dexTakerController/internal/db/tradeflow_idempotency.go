package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ClaimTradeflowIdempotencyKey atomically claims a client idempotency key for a
// new general tradeflow execution. It reports claimed=true when this call won
// the key (a fresh row was inserted with no transaction yet); otherwise the
// key already exists and the bound transaction id is returned (0 while the
// winning request has not finished admission yet). Callers must treat an
// existing key as a replay signal and never start financial steps for it.
func (r *TransactionRepository) ClaimTradeflowIdempotencyKey(ctx context.Context, key string) (existingTxID uint, claimed bool, err error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return 0, false, fmt.Errorf("tradeflow idempotency key is required")
	}
	res := r.db.WithContext(ctx).Exec(`INSERT INTO tradeflow_idempotency_keys(key) VALUES(?) ON CONFLICT(key) DO NOTHING`, key)
	if res.Error != nil {
		return 0, false, fmt.Errorf("claim tradeflow idempotency key: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return 0, true, nil
	}
	var txID sql.NullInt64
	if err := r.db.WithContext(ctx).Raw(`SELECT transaction_id FROM tradeflow_idempotency_keys WHERE key=?`, key).Scan(&txID).Error; err != nil {
		return 0, false, fmt.Errorf("load tradeflow idempotency key: %w", err)
	}
	if txID.Valid && txID.Int64 > 0 {
		return uint(txID.Int64), false, nil
	}
	return 0, false, nil
}

// BindTradeflowIdempotencyKey attaches a claimed key to its Started row and,
// when quoteID is set, the execution quote it was confirmed with. Binding is
// idempotent for the same (key, transaction); a key bound to another trade is
// a conflict. Callers invoke this immediately after creating the Started row,
// still before any financial step.
func (r *TransactionRepository) BindTradeflowIdempotencyKey(ctx context.Context, key string, transactionID uint, quoteID string) error {
	key = strings.TrimSpace(key)
	if key == "" || transactionID == 0 {
		return fmt.Errorf("tradeflow idempotency key and transaction are required")
	}
	quoteID = strings.TrimSpace(quoteID)
	res := r.db.WithContext(ctx).Exec(`UPDATE tradeflow_idempotency_keys SET transaction_id=?, quote_id=NULLIF(?, '')::uuid
		WHERE key=? AND (transaction_id IS NULL OR transaction_id=?)`, transactionID, quoteID, key, transactionID)
	if res.Error != nil {
		return fmt.Errorf("bind tradeflow idempotency key: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("tradeflow idempotency key is already bound to another trade")
	}
	return nil
}

// ReleaseTradeflowIdempotencyKey drops a claimed-but-unbound key so the same
// key can be retried after a failure that happened before the Started row was
// created (read-only pre-trade checks, address resolution). Bound keys are
// never released: the trade owns durable state from then on.
func (r *TransactionRepository) ReleaseTradeflowIdempotencyKey(ctx context.Context, key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	if err := r.db.WithContext(ctx).Exec(`DELETE FROM tradeflow_idempotency_keys WHERE key=? AND transaction_id IS NULL`, key).Error; err != nil {
		return fmt.Errorf("release tradeflow idempotency key: %w", err)
	}
	return nil
}
