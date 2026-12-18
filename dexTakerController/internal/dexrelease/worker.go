// Package dexrelease implements Stage 6 of the bid journey: releasing the escrowed BTC to
// the counterparty buyer. The fiat controller owns stages 4–5 and tells us through the
// webhook when the fiat has landed. Because that call can be lost (network error, taker
// restart dropping the in-memory queue), the worker also sweeps the database for
// DexFiatHasArrived rows at start-up and on a ticker, and parks a row for operator
// review after repeated failed releases.
package dexrelease

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
)

const (
	defaultQueueSize  = 256
	defaultMaxRetries = 3
	retryBackoff      = 3 * time.Second

	// DefaultSweepInterval is how often the worker re-enqueues release-pending rows.
	DefaultSweepInterval = 2 * time.Minute
	// DefaultMaxFailures is how many consecutive failed release jobs a trade may
	// accumulate before the worker stops retrying it and parks it for review.
	DefaultMaxFailures = 5
)

// pendingLister finds rows that still await a BTC release (satisfied by
// *db.TransactionRepository).
type pendingLister interface {
	ListReleasePendingTransactionIDs(ctx context.Context) ([]uint, error)
}

// anomalyNotifier sends an operator alert (satisfied by *dexnotify.AnomalyNotifier).
type anomalyNotifier interface {
	NotifyAnomaly(ctx context.Context, exchange, tradeID, reason, detail string) error
}

// txStore is the transaction-row access the worker needs (satisfied by
// *db.TransactionRepository).
type txStore interface {
	GetTransaction(id uint) (*db.Transaction, error)
	UpdateTransaction(tx *db.Transaction) error
}

// releaser performs the venue release (satisfied by *dexaccount.Releaser).
type releaser interface {
	Release(ctx context.Context, in dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error)
}

type securityDepositReturner interface {
	ReturnSecurityDeposit(ctx context.Context, in dexaccount.SecurityDepositReturnInput) (*dexaccount.SecurityDepositReturnResult, error)
}

// Worker drains a queue of transaction ids and releases each one's escrowed BTC. Jobs are
// produced by Enqueue (webhook handler, other callers) and by the periodic sweep; a single
// goroutine consumes them serially so concurrent signing can't race.
type Worker struct {
	repo       txStore
	releaser   releaser
	returner   securityDepositReturner
	lister     pendingLister
	notifier   anomalyNotifier
	jobs       chan uint
	maxRetries int

	sweepInterval time.Duration
	maxFailures   int

	mu       sync.Mutex
	pending  map[uint]struct{} // queued or in flight
	failures map[uint]int      // consecutive failed jobs per transaction
}

// NewWorker creates a release worker. When repo can list release-pending rows (the
// real repository can), the worker sweeps for them on Run start and every sweep interval.
func NewWorker(repo txStore, rel releaser) *Worker {
	w := &Worker{
		repo:          repo,
		releaser:      rel,
		jobs:          make(chan uint, defaultQueueSize),
		maxRetries:    defaultMaxRetries,
		sweepInterval: DefaultSweepInterval,
		maxFailures:   DefaultMaxFailures,
		pending:       make(map[uint]struct{}),
		failures:      make(map[uint]int),
	}
	if returner, ok := rel.(securityDepositReturner); ok {
		w.returner = returner
	}
	if lister, ok := repo.(pendingLister); ok {
		w.lister = lister
	}
	return w
}

// WithAnomalyNotifier sets the operator alert sink used when a trade is given up on.
func (w *Worker) WithAnomalyNotifier(n anomalyNotifier) *Worker {
	w.notifier = n
	return w
}

// WithSweepInterval overrides how often release-pending rows are re-enqueued
// (non-positive keeps the default).
func (w *Worker) WithSweepInterval(d time.Duration) *Worker {
	if d > 0 {
		w.sweepInterval = d
	}
	return w
}

// WithMaxFailures overrides how many consecutive failed jobs a trade may have before it
// is parked for review (non-positive keeps the default).
func (w *Worker) WithMaxFailures(n int) *Worker {
	if n > 0 {
		w.maxFailures = n
	}
	return w
}

// Enqueue submits a transaction id for release. It is non-blocking and dedupe-safe: an id
// that is already queued or in flight is accepted without queueing it again. It returns
// false only if the queue is full (the caller should retry — release is idempotent).
func (w *Worker) Enqueue(txID uint) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.pending[txID]; ok {
		return true
	}
	select {
	case w.jobs <- txID:
		w.pending[txID] = struct{}{}
		return true
	default:
		return false
	}
}

// Run sweeps once, then consumes release jobs and re-sweeps every sweep interval until
// ctx is cancelled.
func (w *Worker) Run(ctx context.Context) {
	w.sweep(ctx)
	ticker := time.NewTicker(w.sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.sweep(ctx)
		case txID := <-w.jobs:
			w.process(ctx, txID)
		}
	}
}

// sweep enqueues every DexFiatHasArrived row that is not complete. Enqueue skips ids that
// are already queued or in flight.
func (w *Worker) sweep(ctx context.Context) {
	if w.lister == nil {
		return
	}
	ids, err := w.lister.ListReleasePendingTransactionIDs(ctx)
	if err != nil {
		log.Printf("dexrelease: sweep: %v", err)
		return
	}
	for _, id := range ids {
		if !w.Enqueue(id) {
			log.Printf("dexrelease: sweep: queue full, tx %d waits for the next sweep", id)
			return
		}
	}
}

// process runs one release job and tracks consecutive failures for the trade.
func (w *Worker) process(ctx context.Context, txID uint) {
	err := w.releaseWithRetry(ctx, txID)

	w.mu.Lock()
	delete(w.pending, txID)
	failures := 0
	if err == nil {
		delete(w.failures, txID)
	} else if ctx.Err() == nil {
		w.failures[txID]++
		failures = w.failures[txID]
	}
	w.mu.Unlock()

	if err == nil || ctx.Err() != nil {
		return
	}
	log.Printf("dexrelease: tx %d release failed after retries (%d/%d): %v", txID, failures, w.maxFailures, err)
	if failures >= w.maxFailures {
		w.giveUp(ctx, txID, failures, err)
		w.mu.Lock()
		delete(w.failures, txID)
		w.mu.Unlock()
	}
}

// giveUp parks a still-unreleased fiat-arrived trade for operator review so the sweep stops
// retrying it, and alerts the operator. The buyer has paid, so the BTC must be released
// by hand on the venue.
func (w *Worker) giveUp(ctx context.Context, txID uint, failures int, cause error) {
	tx, err := w.repo.GetTransaction(txID)
	if err != nil {
		log.Printf("dexrelease: tx %d give up: load transaction: %v", txID, err)
		return
	}
	if tx.TransactionComplete || tx.Status != db.StatusDexFiatHasArrived {
		return // released or moved on meanwhile; nothing to park
	}
	meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
	exchange := deriveExchange(tx, meta)
	reason := fmt.Sprintf("BTC release failed %d times after the fiat arrived: %v", failures, cause)
	tx.SetStatus(db.StatusTransactionNeedsReview, reason)
	if err := w.repo.UpdateTransaction(tx); err != nil {
		log.Printf("dexrelease: tx %d give up: mark needs review: %v", txID, err)
		return
	}
	log.Printf("dexrelease: tx %d parked for review after %d failed releases on %s", txID, failures, exchange)
	if w.notifier == nil {
		return
	}
	tradeID := meta.ContractID()
	if tradeID == "" {
		tradeID = fmt.Sprintf("tx %d", txID)
	}
	detail := fmt.Sprintf("Transaction %d: fiat received but BTC release failed %d times; retries stopped and the trade is marked TransactionNeedsReview. Release on %s by hand.\nLast error: %v", txID, failures, exchange, cause)
	if err := w.notifier.NotifyAnomaly(ctx, exchange, tradeID, "BTC release stuck", detail); err != nil {
		log.Printf("dexrelease: tx %d give up: telegram alert: %v", txID, err)
	}
}

// releaseWithRetry retries transient failures a few times. A persistent
// post-release collateral-return failure is parked for operator review; failures
// before the DEX release leave the row retryable by a later webhook.
func (w *Worker) releaseWithRetry(ctx context.Context, txID uint) error {
	var lastErr error
	for attempt := 1; attempt <= w.maxRetries; attempt++ {
		if err := w.release(ctx, txID); err != nil {
			lastErr = err
			log.Printf("dexrelease: tx %d release attempt %d/%d: %v", txID, attempt, w.maxRetries, err)
			if attempt < w.maxRetries {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(retryBackoff):
				}
			}
			continue
		}
		return nil
	}
	if err := w.markDepositReturnNeedsReview(txID, lastErr); err != nil {
		return fmt.Errorf("%v; persist security-deposit review state: %w", lastErr, err)
	}
	return lastErr
}

// release performs one idempotent release for a transaction id.
func (w *Worker) release(ctx context.Context, txID uint) error {
	tx, err := w.repo.GetTransaction(txID)
	if err != nil {
		return fmt.Errorf("load transaction: %w", err)
	}

	if tx.TransactionComplete {
		return nil
	}
	securityDepositBTC := hedgelessSecurityDepositBTC(tx)
	needsDepositReturn := tx.TradeMode == "hedgeless_double_collateral" && securityDepositBTC > 1e-12
	releaseDone := !tx.DexBtcRelease.IsZero() || tx.Status == db.StatusDexPositionReleased
	if releaseDone && (!needsDepositReturn || tx.BTCPoolRefillStatus == "restored" || tx.BTCPoolRefillStatus == "needs_review") {
		return nil
	}
	// Only release once the fiat controller has advanced the row to fiat-arrived.
	if !releaseDone && tx.Status != db.StatusDexFiatHasArrived {
		return fmt.Errorf("transaction %d not releasable in status %q", txID, tx.Status)
	}

	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return fmt.Errorf("parse DexOfferCreation: %w", err)
	}
	exchange := deriveExchange(tx, meta)
	contractID := meta.ContractID()
	if contractID == "" {
		return fmt.Errorf("transaction %d has no contract_id in execution", txID)
	}

	if !releaseDone {
		result, err := w.releaser.Release(ctx, dexaccount.ReleaseInput{Exchange: exchange, ContractID: contractID, RequestID: uint64(tx.ID)})
		if err != nil {
			return fmt.Errorf("release on %s: %w", exchange, err)
		}

		// Persist the DEX release before initiating the separate collateral
		// return. A retry can then resume without re-broadcasting the release.
		latest, err := w.repo.GetTransaction(tx.ID)
		if err != nil {
			return fmt.Errorf("reload transaction after release: %w", err)
		}
		tx = latest
		meta, err = db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil {
			return fmt.Errorf("parse latest DexOfferCreation: %w", err)
		}
		tx.DexBtcRelease = time.Now().UTC()
		tx.SetStatus(db.StatusDexPositionReleased, "")
		if meta.Execution == nil {
			meta.Execution = map[string]any{}
		}
		if result != nil && result.ReleaseTxID != "" {
			meta.Execution["release_tx_id"] = result.ReleaseTxID
		}
		meta.Execution["released_at"] = tx.DexBtcRelease.Format(time.RFC3339)
		if raw, mErr := db.MarshalDexOfferCreation(meta); mErr == nil {
			tx.DexOfferCreation = raw
		}
		if err := w.repo.UpdateTransaction(tx); err != nil {
			return fmt.Errorf("persist release: %w", err)
		}
		releaseTxID := ""
		if result != nil {
			releaseTxID = result.ReleaseTxID
		}
		log.Printf("dexrelease: tx %d released on %s (release_tx=%s)", txID, exchange, releaseTxID)
	}
	if !needsDepositReturn {
		return nil
	}
	return w.returnSecurityDeposit(ctx, tx, exchange, contractID, securityDepositBTC)
}

type depositReturnAudit struct {
	Method      string    `json:"method,omitempty"`
	Status      string    `json:"status,omitempty"`
	Destination string    `json:"destination,omitempty"`
	AmountBTC   float64   `json:"amount_btc,omitempty"`
	TxID        string    `json:"txid,omitempty"`
	Memo        string    `json:"memo,omitempty"`
	Attempts    int       `json:"attempts,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

func hedgelessSecurityDepositBTC(tx *db.Transaction) float64 {
	if tx == nil {
		return 0
	}
	return math.Max(0, tx.BTCRequiredLiquidity-tx.CexBitcoinAmount)
}

func updateDepositReturnAudit(tx *db.Transaction, mutate func(*depositReturnAudit)) error {
	var details map[string]json.RawMessage
	if len(tx.BTCPoolRefillDetails) > 0 {
		if err := json.Unmarshal(tx.BTCPoolRefillDetails, &details); err != nil {
			return err
		}
	}
	if details == nil {
		details = make(map[string]json.RawMessage)
	}
	var audit depositReturnAudit
	if raw := details["security_deposit_return"]; len(raw) > 0 {
		_ = json.Unmarshal(raw, &audit)
	}
	mutate(&audit)
	raw, err := json.Marshal(audit)
	if err != nil {
		return err
	}
	details["security_deposit_return"] = raw
	tx.BTCPoolRefillDetails, err = json.Marshal(details)
	return err
}

func readDepositReturnAudit(tx *db.Transaction) depositReturnAudit {
	var details struct {
		SecurityDepositReturn depositReturnAudit `json:"security_deposit_return"`
	}
	_ = json.Unmarshal(tx.BTCPoolRefillDetails, &details)
	return details.SecurityDepositReturn
}

func (w *Worker) returnSecurityDeposit(ctx context.Context, tx *db.Transaction, exchange, contractID string, amountBTC float64) error {
	if w.returner == nil {
		return fmt.Errorf("security-deposit return is not configured")
	}
	latest, err := w.repo.GetTransaction(tx.ID)
	if err != nil {
		return fmt.Errorf("reload transaction before security-deposit return: %w", err)
	}
	tx = latest
	if audit := readDepositReturnAudit(tx); audit.Status == "initiated" || audit.Status == "returned" {
		return nil
	}
	destination := strings.TrimSpace(tx.HubAddress)
	if destination == "" {
		meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
		destination = strings.TrimSpace(meta.LNDReceiveAddress)
	}
	if destination == "" {
		return fmt.Errorf("transaction %d has no LND pool address", tx.ID)
	}
	memo := fmt.Sprintf("hedgeless-deposit-return-%d", tx.ID)
	if err := updateDepositReturnAudit(tx, func(a *depositReturnAudit) {
		a.Status = "pending"
		a.Destination = destination
		a.AmountBTC = amountBTC
		a.Memo = memo
		a.Attempts++
		a.LastError = ""
		a.UpdatedAt = time.Now().UTC()
	}); err != nil {
		return err
	}
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return fmt.Errorf("persist security-deposit return intent: %w", err)
	}

	result, err := w.returner.ReturnSecurityDeposit(ctx, dexaccount.SecurityDepositReturnInput{
		Exchange: exchange, ContractID: contractID, RequestID: uint64(tx.ID), PoolAddress: destination, Memo: memo,
	})
	if err != nil {
		if latest, reloadErr := w.repo.GetTransaction(tx.ID); reloadErr == nil {
			tx = latest
		}
		_ = updateDepositReturnAudit(tx, func(a *depositReturnAudit) {
			a.LastError = err.Error()
			a.UpdatedAt = time.Now().UTC()
		})
		_ = w.repo.UpdateTransaction(tx)
		return fmt.Errorf("return security deposit on %s: %w", exchange, err)
	}
	latest, err = w.repo.GetTransaction(tx.ID)
	if err != nil {
		return fmt.Errorf("reload transaction after security-deposit return: %w", err)
	}
	tx = latest
	if err := updateDepositReturnAudit(tx, func(a *depositReturnAudit) {
		a.Status = "initiated"
		a.LastError = ""
		a.UpdatedAt = time.Now().UTC()
		if result != nil {
			a.Method = result.Method
			a.TxID = result.TxID
		}
	}); err != nil {
		return err
	}
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return fmt.Errorf("persist security-deposit return receipt: %w", err)
	}
	return nil
}

func (w *Worker) markDepositReturnNeedsReview(txID uint, cause error) error {
	tx, err := w.repo.GetTransaction(txID)
	if err != nil || tx == nil || tx.TradeMode != "hedgeless_double_collateral" || tx.DexBtcRelease.IsZero() {
		return err
	}
	if err := updateDepositReturnAudit(tx, func(a *depositReturnAudit) {
		a.Status = "needs_review"
		if cause != nil {
			a.LastError = cause.Error()
		}
		a.UpdatedAt = time.Now().UTC()
	}); err != nil {
		return err
	}
	tx.BTCPoolRefillStatus = "needs_review"
	return w.repo.UpdateTransaction(tx)
}

// deriveExchange resolves the DEX venue slug from offer metadata, falling back to the
// transaction's Dex column (which carries no bisq vs bisq2 distinction).
func deriveExchange(tx *db.Transaction, meta db.DexOfferMeta) string {
	if ex := strings.TrimSpace(meta.Exchange()); ex != "" {
		return ex
	}
	switch tx.Dex {
	case db.DexHodlHodl:
		return "hodlhodl"
	case db.DexBisq:
		return "bisq"
	case db.DexBisq2:
		return "bisq2"
	case db.DexRoboSats:
		return "robosats"
	default:
		return strings.ToLower(string(tx.Dex))
	}
}
