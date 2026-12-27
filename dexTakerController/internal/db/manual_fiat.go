package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ManualFiatSource marks fiat-arrival evidence recorded by an operator instead
// of a matched payment notification.
const ManualFiatSource = "operator_manual"

// ManualFiatEvidence is stored in transactions.dex_fiat_arrival when an
// operator confirms that the fiat arrived.
type ManualFiatEvidence struct {
	AccountID int64     `json:"account_id"`
	Source    string    `json:"source"`
	Operator  string    `json:"operator"`
	Timestamp time.Time `json:"timestamp"`
	Note      string    `json:"note,omitempty"`
}

// Errors returned by ConfirmFiatReceivedManually when the conditional update
// did not apply. The current transaction is returned alongside them.
var (
	ErrManualFiatNotFound         = errors.New("transaction not found")
	ErrManualFiatAlreadyConfirmed = errors.New("fiat arrival is already confirmed for this transaction")
	ErrManualFiatWrongStatus      = errors.New("transaction is not waiting for fiat")
)

// ConfirmFiatReceivedManually advances a bid from DexPositionTaken to
// DexFiatHasArrived with operator evidence. The update is conditional on the
// current status, so it is race-safe against a concurrent fiat-controller
// confirmation (which uses the same WHERE status='DexPositionTaken' guard):
// exactly one of them advances the row, the other sees zero rows affected.
func (r *TransactionRepository) ConfirmFiatReceivedManually(ctx context.Context, id uint, evidence ManualFiatEvidence) (*Transaction, error) {
	current, err := r.GetTransaction(id)
	if err != nil {
		if strings.Contains(err.Error(), "transaction not found") {
			return nil, ErrManualFiatNotFound
		}
		return nil, err
	}
	if current.Status == StatusDexPositionTaken && !current.TransactionComplete && current.Direction == "bid" {
		evidence.AccountID, err = r.verifyReceivingAccount(ctx, current)
		if err != nil {
			return current, err
		}
	}
	evidence.Source = ManualFiatSource
	if evidence.Timestamp.IsZero() {
		evidence.Timestamp = time.Now().UTC()
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return nil, fmt.Errorf("encode manual fiat evidence: %w", err)
	}
	res := r.db.WithContext(ctx).Exec(`
		UPDATE transactions
		SET status = ?, status_reason = NULL, dex_fiat_arrival = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND status = ? AND COALESCE(transaction_complete, FALSE) = FALSE
		  AND direction = 'bid' AND deleted_at IS NULL AND updated_at=?
          AND EXISTS (SELECT 1 FROM payment_methods pm JOIN accounts a ON a.id=pm.account_id
                      WHERE lower(pm.name)=lower(transactions.payment_method) AND pm.is_active AND a.is_active AND a.id=?)
	`, StatusDexFiatHasArrived, string(raw), id, StatusDexPositionTaken, current.UpdatedAt, evidence.AccountID)
	if res.Error != nil {
		return nil, fmt.Errorf("confirm fiat received: %w", res.Error)
	}
	tx, loadErr := r.GetTransaction(id)
	if res.RowsAffected == 1 {
		if loadErr != nil {
			return nil, fmt.Errorf("reload transaction after manual fiat confirmation: %w", loadErr)
		}
		return tx, nil
	}
	if loadErr != nil {
		if strings.Contains(loadErr.Error(), "transaction not found") {
			return nil, ErrManualFiatNotFound
		}
		return nil, loadErr
	}
	switch {
	case tx.Status == StatusDexFiatHasArrived || tx.Status == StatusDexPositionReleased || !tx.DexBtcRelease.IsZero():
		return tx, ErrManualFiatAlreadyConfirmed
	default:
		return tx, ErrManualFiatWrongStatus
	}
}
