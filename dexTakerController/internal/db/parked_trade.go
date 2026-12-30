package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"dexTakerController/internal/swap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Decisions an operator can make about a trade parked for review.
const (
	ReviewResumeRelease = "resume_release"
	ReviewClose         = "close"
	// ReviewRetryRefill repeats a replacement purchase that bought nothing.
	ReviewRetryRefill = "retry_refill"
)

// ReviewResolution is the audit record of one operator decision. It stays in
// the trade's metadata next to the evidence it was based on.
type ReviewResolution struct {
	Action         string            `json:"action"`
	Operator       string            `json:"operator"`
	Note           string            `json:"note,omitempty"`
	At             time.Time         `json:"at"`
	PreviousStatus TransactionStatus `json:"previous_status"`
	PreviousReason string            `json:"previous_reason,omitempty"`
}

var (
	// ErrNotParked means a worker still owns the trade, or it is finished.
	ErrNotParked = errors.New("trade is not parked for review")
	// ErrNotResumable means the release worker did not park this trade.
	ErrNotResumable = errors.New("trade has no paid release to resume")
	// ErrTradeStillActive means a worker or swap can still move this trade's funds.
	ErrTradeStillActive = errors.New("trade still has work in progress")
)

// ParkedForReview reports whether all workers have stopped on tx and only an
// operator can move it on. A released hedgeless trade is parked when its pool
// refill is; while its DEX sale is still running, it is not.
func ParkedForReview(tx *Transaction) bool {
	if tx == nil {
		return false
	}
	if tx.Status == StatusDexPositionReleased {
		return tx.TradeMode == "hedgeless_double_collateral" && tx.BTCPoolRefillStatus == "needs_review"
	}
	return !tx.TransactionComplete && strings.HasSuffix(string(tx.Status), "NeedsReview")
}

// closedByOperator reports whether an operator settled the trade by hand.
func (m DexOfferMeta) closedByOperator() bool {
	for _, r := range m.ReviewResolutions {
		if r.Action == ReviewClose {
			return true
		}
	}
	return false
}

// resolve appends the decision and returns the columns that record it.
func (m *DexOfferMeta) resolve(row *Transaction, action, operator, note string) (map[string]any, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !now.After(row.UpdatedAt) {
		now = row.UpdatedAt.Add(time.Microsecond)
	}
	res := ReviewResolution{Action: action, Operator: operator, Note: note, At: now, PreviousStatus: row.Status}
	if row.StatusReason != nil {
		res.PreviousReason = *row.StatusReason
	}
	m.ReviewResolutions = append(m.ReviewResolutions, res)
	raw, err := MarshalDexOfferCreation(*m)
	if err != nil {
		return nil, err
	}
	return map[string]any{"dex_offer_creation": raw, "updated_at": now}, nil
}

// lockTradeRow loads the row for update and rejects a snapshot that is no
// longer current.
func lockTradeRow(tx *gorm.DB, snapshot *Transaction) (*Transaction, error) {
	var row Transaction
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, snapshot.ID).Error; err != nil {
		return nil, err
	}
	if !row.UpdatedAt.Equal(snapshot.UpdatedAt) {
		return nil, fmt.Errorf("%w: %d", ErrStaleTransaction, row.ID)
	}
	return &row, nil
}

// ResumeRelease hands a paid trade that the release worker parked back to that
// worker. The operator has checked that the venue still holds the BTC. If the
// fiat evidence no longer holds up, the trade goes back to waiting for fiat
// instead, where it needs a new confirmation.
func (r *TransactionRepository) ResumeRelease(ctx context.Context, snapshot *Transaction, operator, note string) (*Transaction, error) {
	unlock, err := r.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := lockTradeRow(tx, snapshot)
		if err != nil {
			return err
		}
		meta, err := ParseDexOfferCreation(row.DexOfferCreation)
		if err != nil {
			return err
		}
		if row.Status != StatusTransactionNeedsReview || row.TransactionComplete || !row.DexBtcRelease.IsZero() ||
			len(row.DexFiatArrival) == 0 || meta.RefundHedge != nil || meta.ContractID() == "" {
			return ErrNotResumable
		}
		status := StatusDexFiatHasArrived
		if err := (&TransactionRepository{db: tx}).VerifyFiatArrivalEvidence(ctx, row); errors.Is(err, ErrInvalidFiatEvidence) {
			status = StatusDexPositionTaken
		} else if err != nil {
			return err
		}
		meta.ReleaseIntent, meta.AwaitingBuyerSince = nil, nil
		columns, err := meta.resolve(row, ReviewResumeRelease, operator, note)
		if err != nil {
			return err
		}
		columns["status"], columns["status_reason"] = status, nil
		return tx.Model(row).UpdateColumns(columns).Error
	})
	if err != nil {
		return nil, err
	}
	return r.GetTransaction(snapshot.ID)
}

// CloseParkedTrade ends a parked trade that an operator settled by hand and
// frees everything it reserved. It moves no funds and keeps all evidence. New
// trades stay blocked until the settlement statement is recorded. The caller
// has verified that snapshot's hedge is flat.
func (r *TransactionRepository) CloseParkedTrade(ctx context.Context, snapshot *Transaction, operator, note string) (*Transaction, error) {
	unlock, err := r.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := lockTradeRow(tx, snapshot)
		if err != nil {
			return err
		}
		if !ParkedForReview(row) {
			return ErrNotParked
		}
		meta, err := ParseDexOfferCreation(row.DexOfferCreation)
		if err != nil {
			return err
		}
		if err := rejectActiveWork(tx, row.ID); err != nil {
			return err
		}
		columns, err := meta.resolve(row, ReviewClose, operator, note)
		if err != nil {
			return err
		}
		reason := fmt.Sprintf("Closed by %s. %s", operator, note)
		columns["transaction_complete"], columns["status_reason"] = true, reason
		if row.TradeMode == "hedgeless_double_collateral" {
			columns["btc_pool_refill_status"] = "restored"
		}
		if err := tx.Model(row).UpdateColumns(columns).Error; err != nil {
			return err
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM bisq_execution_reservations WHERE transaction_id=?`, []any{row.ID}},
			{`UPDATE robosats_trade_sessions SET reservation_active=FALSE,
				phase=CASE WHEN phase='chat_sent' THEN phase ELSE 'needs_review' END, updated_at=now()
				WHERE transaction_id=? AND reservation_active`, []any{row.ID}},
			{`UPDATE robosats_execution_jobs SET state='done', last_error=?, updated_at=now() WHERE transaction_id=?`, []any{reason, row.ID}},
			{`UPDATE liquidity_reservations SET state='released' WHERE trade_id=? AND state='active'`, []any{row.ID}},
			{`UPDATE submarine_swaps SET state=?, updated_at=now() WHERE trade_id=? AND state IN (?,?)`,
				[]any{swap.StateClosed, row.ID, swap.StateFundingPending, swap.StateNeedsReview}},
		} {
			if err := tx.Exec(q.sql, q.args...).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.GetTransaction(snapshot.ID)
}

// rejectActiveWork refuses rows that only look parked. An admitted RoboSats job
// already has the review status while it waits for its worker, and a funded swap
// still settles or refunds by itself.
func rejectActiveWork(tx *gorm.DB, id uint) error {
	var active struct{ Job, Run, Swap bool }
	if err := tx.Raw(`SELECT
		EXISTS(SELECT FROM robosats_execution_jobs WHERE transaction_id=? AND state IN ('queued','running')) AS job,
		EXISTS(SELECT FROM bisq_execution_runs WHERE transaction_id=? AND stage NOT IN (?,?)) AS run,
		EXISTS(SELECT FROM submarine_swaps WHERE trade_id=? AND state IN (?,?)) AS swap`,
		id, id, BisqStageReviewRequired, BisqStageTaken, id, swap.StateFunded, swap.StateRefundPending).Scan(&active).Error; err != nil {
		return err
	}
	switch {
	case active.Job:
		return fmt.Errorf("%w: the RoboSats worker still owns it", ErrTradeStillActive)
	case active.Run:
		return fmt.Errorf("%w: the Bisq worker still owns it", ErrTradeStillActive)
	case active.Swap:
		return fmt.Errorf("%w: its submarine swap is still settling or being refunded", ErrTradeStillActive)
	}
	return nil
}
