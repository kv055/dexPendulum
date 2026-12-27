package db

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Reject ambiguous case-insensitive matches as well as inactive accounts.
func (r *TransactionRepository) ActiveFiatAccount(ctx context.Context, method string) (int64, error) {
	var id int64
	err := r.db.WithContext(ctx).Raw(`SELECT min(a.id) FROM payment_methods pm JOIN accounts a ON a.id=pm.account_id
 WHERE lower(pm.name)=lower(?) AND pm.is_active AND a.is_active HAVING count(*)=1`, strings.TrimSpace(method)).Row().Scan(&id)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%w: no unique active receiving account for %q", ErrInvalidFiatEvidence, method)
	}
	return id, nil
}

func (r *TransactionRepository) verifyReceivingAccount(ctx context.Context, tx *Transaction) (int64, error) {
	var meta struct {
		Order struct {
			Account int64 `json:"fiat_account_id"`
		} `json:"tradeflow_order"`
		Bisq *BisqExecutionPlan `json:"bisq_execution"`
	}
	if err := json.Unmarshal(tx.DexOfferCreation, &meta); err != nil {
		return 0, fmt.Errorf("%w: unreadable receiving account snapshot", ErrInvalidFiatEvidence)
	}
	id := meta.Order.Account
	if meta.Bisq != nil {
		if id != 0 && id != meta.Bisq.LocalAccountID {
			return 0, fmt.Errorf("%w: conflicting receiving accounts", ErrInvalidFiatEvidence)
		}
		id = meta.Bisq.LocalAccountID
	}
	if id <= 0 {
		return 0, fmt.Errorf("%w: missing original receiving account", ErrInvalidFiatEvidence)
	}
	active, err := r.ActiveFiatAccount(ctx, tx.PaymentMethod)
	if err != nil {
		return 0, err
	}
	if id != active {
		return 0, fmt.Errorf("%w: receiving account changed since admission", ErrInvalidFiatEvidence)
	}
	return id, nil
}
