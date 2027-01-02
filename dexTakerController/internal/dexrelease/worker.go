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
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/releaseerr"
	"github.com/cenkalti/backoff/v5"
)

const (
	defaultQueueSize  = 256
	defaultMaxRetries = 3
	retryBackoff      = 3 * time.Second

	// DefaultSweepInterval is how often the worker re-enqueues release-pending rows.
	DefaultSweepInterval = 2 * time.Minute
	// DefaultMaxFailures is how many consecutive failed release jobs a trade may
	// accumulate before the worker stops retrying it and parks it for review.
	// While the venue is unreachable and no release was sent, the worker only
	// alerts at this count and keeps retrying for DefaultOutageMaxAge.
	DefaultMaxFailures = 5
	// DefaultOutageMaxAge bounds how long the worker retries a release that
	// never reached the venue before it parks the trade for review.
	DefaultOutageMaxAge = 24 * time.Hour
	// DefaultAwaitingBuyerMaxAge bounds how long a paid trade may wait for the
	// buyer to click "payment started/sent" on the DEX before parking for review.
	// Benign awaiting-buyer responses do not count toward DefaultMaxFailures.
	DefaultAwaitingBuyerMaxAge = 24 * time.Hour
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
	db.ExecutionStore
	UpdateTransaction(tx *db.Transaction) error
}

// fiatEvidenceVerifier performs durable database-backed validation of
// transactions.dex_fiat_arrival (satisfied by *db.TransactionRepository).
type fiatEvidenceVerifier interface {
	VerifyFiatArrivalEvidence(ctx context.Context, tx *db.Transaction) error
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
	DeliverBisqEasy func(context.Context, *db.Transaction) error
	repo            txStore
	releaser        releaser
	returner        securityDepositReturner
	lister          pendingLister
	notifier        anomalyNotifier
	jobs            chan uint
	maxRetries      uint

	sweepInterval       time.Duration
	maxFailures         int
	awaitingBuyerMaxAge time.Duration
	outageMaxAge        time.Duration
	now                 func() time.Time

	mu       sync.Mutex
	pending  map[uint]struct{}  // queued or in flight
	failures map[uint]int       // consecutive failed jobs per transaction
	outages  map[uint]time.Time // when a release first failed to reach its venue
}

// NewWorker creates a release worker. When repo can list release-pending rows (the
// real repository can), the worker sweeps for them on Run start and every sweep interval.
func NewWorker(repo txStore, rel releaser) *Worker {
	w := &Worker{
		repo:                repo,
		releaser:            rel,
		jobs:                make(chan uint, defaultQueueSize),
		maxRetries:          defaultMaxRetries,
		sweepInterval:       DefaultSweepInterval,
		maxFailures:         DefaultMaxFailures,
		awaitingBuyerMaxAge: DefaultAwaitingBuyerMaxAge,
		outageMaxAge:        DefaultOutageMaxAge,
		pending:             make(map[uint]struct{}),
		failures:            make(map[uint]int),
		outages:             make(map[uint]time.Time),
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

func (w *Worker) nowTime() time.Time {
	if w != nil && w.now != nil {
		return w.now()
	}
	return time.Now()
}

func isAwaitingBuyerError(err error) bool {
	return errors.Is(err, dexaccount.ErrRoboSatsAwaitingBuyerFiatSent) ||
		errors.Is(err, dexaccount.ErrBisqAwaitingBuyerPaymentStarted) ||
		errors.Is(err, dexaccount.ErrPeachAwaitingBuyerPaymentMade) ||
		errors.Is(err, dexaccount.ErrHodlHodlAwaitingBuyerPaid)
}

// finish takes a job off the queue. reset also forgets its earlier failures.
func (w *Worker) finish(txID uint, reset bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.pending, txID)
	if reset {
		delete(w.failures, txID)
		delete(w.outages, txID)
	}
}

// recordFailure counts a failed job. outage reports since when the venue has
// been unreachable; it is zero unless err proves that no release was sent.
// Outages and other failures are counted separately, so one database error
// during a long outage does not use up the limit.
func (w *Worker) recordFailure(txID uint, err error) (failures int, outage time.Time) {
	unsent := errors.Is(err, releaseerr.NotSent) && !errors.Is(err, releaseerr.Refused)
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.pending, txID)
	since, ongoing := w.outages[txID]
	if unsent != ongoing {
		w.failures[txID] = 0
	}
	w.failures[txID]++
	if !unsent {
		delete(w.outages, txID)
		return w.failures[txID], time.Time{}
	}
	if !ongoing {
		since = w.nowTime()
		w.outages[txID] = since
	}
	return w.failures[txID], since
}

// process runs one release job and tracks consecutive failures for the trade.
func (w *Worker) process(ctx context.Context, txID uint) {
	unlock, err := w.repo.LockExecution(ctx)
	if err != nil {
		w.finish(txID, false)
		log.Printf("dexrelease: deferring tx %d: %v", txID, err)
		return
	}
	defer unlock()
	err = w.releaseWithRetry(ctx, txID)

	if err == nil {
		w.finish(txID, true)
		return
	}
	if ctx.Err() != nil {
		w.finish(txID, false)
		return
	}
	if errors.Is(err, errBuyerDeadline) {
		w.finish(txID, true)
		w.giveUp(ctx, txID, 0, err)
		return
	}
	if isAwaitingBuyerError(err) {
		w.finish(txID, true)
		log.Printf("dexrelease: tx %d awaiting buyer: %v", txID, err)
		return
	}

	failures, outage := w.recordFailure(txID, err)
	log.Printf("dexrelease: tx %d release failed after retries (%d/%d): %v", txID, failures, w.maxFailures, err)
	if !outage.IsZero() && w.nowTime().Sub(outage) < w.outageMaxAge {
		// The buyer has paid and nothing was sent, so another try is safe and
		// wanted as soon as the venue is back.
		if failures == w.maxFailures {
			w.alertOutage(ctx, txID, outage, err)
		}
		return
	}
	if !outage.IsZero() || failures >= w.maxFailures || errors.Is(err, errReleaseUncertain) ||
		errors.Is(err, releaseerr.Refused) || errors.Is(err, db.ErrInvalidFiatEvidence) {
		if depositErr := w.markDepositReturnNeedsReview(ctx, txID, failures, err); depositErr != nil {
			log.Printf("dexrelease: tx %d mark deposit return needs review: %v", txID, depositErr)
		}
		w.giveUp(ctx, txID, failures, err)
		w.finish(txID, true)
	}
}

// alertOutage tells the operator once that a paid trade cannot be released yet.
func (w *Worker) alertOutage(ctx context.Context, txID uint, since time.Time, cause error) {
	if w.notifier == nil {
		return
	}
	tx, err := w.repo.GetTransaction(txID)
	if err != nil {
		log.Printf("dexrelease: tx %d outage alert: load transaction: %v", txID, err)
		return
	}
	meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
	exchange, tradeID := deriveExchange(tx, meta), meta.ContractID()
	detail := fmt.Sprintf("Transaction %d on %s is paid, but the release cannot be sent since %s. Retries continue until %s. %v",
		txID, exchange, since.UTC().Format(time.RFC3339), since.Add(w.outageMaxAge).UTC().Format(time.RFC3339), cause)
	if err := w.notifier.NotifyAnomaly(ctx, exchange, tradeID, "BTC release delayed", detail); err != nil {
		log.Printf("dexrelease: tx %d outage alert: %v", txID, err)
	}
}

// giveUp parks a still-unreleased fiat-arrived trade for operator review so the sweep stops
// retrying it. Operators must check the actual venue outcome first.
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
	reason := fmt.Sprintf("BTC release needs review after %d failed jobs. Check the venue before taking any action. %v", failures, cause)
	alertTitle := "BTC release stuck"
	if errors.Is(cause, releaseerr.NotSent) {
		reason = fmt.Sprintf("BTC release needs review: no release was sent after %d failed jobs. %v", failures, cause)
	}
	if errors.Is(cause, errBuyerDeadline) {
		reason = "BTC release paused for review. " + cause.Error()
	}
	if errors.Is(cause, db.ErrInvalidFiatEvidence) {
		reason = fmt.Sprintf("BTC release blocked: fiat arrival evidence is missing or inconsistent. Verify payment receipt before releasing. %v", cause)
		alertTitle = "BTC release blocked: invalid fiat evidence"
	}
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
	detail := fmt.Sprintf("Transaction %d on %s. Automatic retries stopped. %s", txID, exchange, reason)
	if err := w.notifier.NotifyAnomaly(ctx, exchange, tradeID, alertTitle, detail); err != nil {
		log.Printf("dexrelease: tx %d give up: telegram alert: %v", txID, err)
	}
}

// releaseWithRetry retries transient failures a few times. A persistent
// post-release collateral-return failure is parked for operator review; failures
// before a durable intent leave the row retryable by a later webhook.
// Once the request may have been sent, only a read-only lookup is safe.
func (w *Worker) releaseWithRetry(ctx context.Context, txID uint) error {
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := w.release(ctx, txID)
		if errors.Is(err, errReleaseUncertain) || errors.Is(err, releaseerr.Refused) || errors.Is(err, db.ErrInvalidFiatEvidence) || isAwaitingBuyerError(err) || errors.Is(err, errBuyerDeadline) {
			err = backoff.Permanent(err)
		}
		return struct{}{}, err
	},
		backoff.WithBackOff(backoff.NewConstantBackOff(retryBackoff)),
		backoff.WithMaxTries(w.maxRetries),
		backoff.WithMaxElapsedTime(0),
		backoff.WithNotify(func(err error, wait time.Duration) {
			log.Printf("dexrelease: tx %d release failed: %v; retrying in %s", txID, err, wait)
		}),
	)
	return err
}

var errBuyerDeadline = errors.New("buyer confirmation deadline expired")
var errReleaseUncertain = errors.New("release may have succeeded")

type releaseReader interface {
	ReconcileRelease(context.Context, dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error)
}

// submitRelease writes the intent before the only permitted submission.
// A restart may read venue evidence or park the trade, never submit again.
func (w *Worker) submitRelease(ctx context.Context, tx *db.Transaction, meta *db.DexOfferMeta, in dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error) {
	if intent := meta.ReleaseIntent; intent != nil {
		if intent.Exchange != in.Exchange || intent.Reference != in.ContractID {
			return nil, fmt.Errorf("%w: release identity changed", errReleaseUncertain)
		}
		if reader, ok := w.releaser.(releaseReader); ok {
			result, err := reader.ReconcileRelease(ctx, in)
			if err == nil && result.HasVerifiedPayout() {
				return result, nil
			}
			if err != nil {
				return nil, fmt.Errorf("%w: %v", errReleaseUncertain, err)
			}
		}
		return nil, errReleaseUncertain
	}
	// Always reconcile an existing intent above, even after expiry. Never
	// initiate a fresh release once the durable waiting window has closed.
	if since := meta.AwaitingBuyerSince; since != nil && (since.IsZero() || since.After(w.nowTime()) || w.nowTime().Sub(*since) >= w.awaitingBuyerMaxAge) {
		return nil, fmt.Errorf("%w (waiting since %s)", errBuyerDeadline, since.UTC().Format(time.RFC3339))
	}
	meta.ReleaseIntent = &db.VenueIntent{Exchange: in.Exchange, Reference: in.ContractID, StartedAt: time.Now().UTC()}
	raw, err := db.MarshalDexOfferCreation(*meta)
	if err != nil {
		return nil, err
	}
	tx.DexOfferCreation = raw
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return nil, fmt.Errorf("persist release intent: %w", err)
	}
	result, err := w.releaser.Release(ctx, in)
	if err != nil || result == nil {
		// No release was sent because the buyer has not marked the payment
		// yet. The sweep tries again once the buyer confirms.
		if isAwaitingBuyerError(err) {
			if meta.AwaitingBuyerSince == nil {
				since := w.nowTime().UTC()
				meta.AwaitingBuyerSince = &since
			}
			return nil, w.dropReleaseIntent(tx, meta, err)
		}
		// A lost response may hide a completed payout. Read once before
		// parking. Never submit the release a second time.
		if reader, ok := w.releaser.(releaseReader); ok {
			proof, lookupErr := reader.ReconcileRelease(ctx, in)
			if lookupErr == nil && proof.HasVerifiedPayout() {
				return proof, nil
			}
		}
		if errors.Is(err, releaseerr.NotSent) {
			return nil, w.dropReleaseIntent(tx, meta, err)
		}
		if err == nil {
			err = errors.New("empty receipt")
		}
		return nil, fmt.Errorf("%w: %v", errReleaseUncertain, err)
	}
	return result, nil
}

// dropReleaseIntent forgets an intent whose request never left, so that a later
// job may submit it. It returns cause, or an uncertain error if the row still
// holds the intent.
func (w *Worker) dropReleaseIntent(tx *db.Transaction, meta *db.DexOfferMeta, cause error) error {
	meta.ReleaseIntent = nil
	raw, err := db.MarshalDexOfferCreation(*meta)
	if err != nil {
		return fmt.Errorf("%w: encode retry: %v", errReleaseUncertain, err)
	}
	tx.DexOfferCreation = raw
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return fmt.Errorf("%w: persist retry: %v", errReleaseUncertain, err)
	}
	return cause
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
	if releaseDone && (!needsDepositReturn || tx.BTCPoolRefillStatus == "restored" || readDepositReturnAudit(tx).Status == "needs_review") {
		return nil
	}
	// Only release once the fiat controller has advanced the row to fiat-arrived
	// AND durable, consistent fiat arrival evidence is verified.
	if !releaseDone && tx.Status != db.StatusDexFiatHasArrived {
		return fmt.Errorf("transaction %d not releasable in status %q", txID, tx.Status)
	}
	if !releaseDone {
		if err := w.verifyFiatEvidence(ctx, tx); err != nil {
			return fmt.Errorf("transaction %d fiat evidence check failed: %w", txID, err)
		}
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
		easy := db.DexPlatformFromSlug(exchange) == db.DexBisq2
		if easy != (tx.Dex == db.DexBisq2) {
			return fmt.Errorf("bisq2: inconsistent release identity")
		}
		if easy && w.DeliverBisqEasy == nil {
			return fmt.Errorf("bisq2: delivery worker unavailable")
		}
		var result *dexaccount.ReleaseResult
		if !easy || meta.Execution["bisq2_fiat_confirmed"] != contractID {
			result, err = w.submitRelease(ctx, tx, &meta, dexaccount.ReleaseInput{Exchange: exchange, ContractID: contractID, RequestID: uint64(tx.ID), Execution: meta.Execution})
			if err != nil {
				return fmt.Errorf("release on %s: %w", exchange, err)
			}
			if easy {
				meta.ReleaseIntent = nil
				meta.Execution["bisq2_fiat_confirmed"] = contractID
				tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
				if err != nil {
					return err
				}
				if err = w.repo.UpdateTransaction(tx); err != nil {
					return fmt.Errorf("persist Bisq Easy fiat confirmation: %w", err)
				}
			}
		}
		if easy {
			if err = w.DeliverBisqEasy(ctx, tx); err != nil {
				return fmt.Errorf("deliver Bisq Easy payment: %w", err)
			}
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
		if easy && !meta.HasBisqEasyDelivery(tx.CexToDexWithdrawalTxDetails) {
			return fmt.Errorf("bisq2: missing durable delivery receipt")
		}
		if tx.Status != db.StatusDexFiatHasArrived || meta.ContractID() != contractID || deriveExchange(tx, meta) != exchange {
			return fmt.Errorf("%w: transaction changed during release", errReleaseUncertain)
		}
		meta.ReleaseIntent = nil
		meta.AwaitingBuyerSince = nil
		tx.DexBtcRelease = time.Now().UTC()
		tx.SetStatus(db.StatusDexPositionReleased, "")
		if meta.Execution == nil {
			meta.Execution = map[string]any{}
		}
		if result != nil && result.ReleaseTxID != "" {
			meta.Execution["release_tx_id"] = result.ReleaseTxID
		}
		meta.Execution["released_at"] = tx.DexBtcRelease.Format(time.RFC3339)
		raw, mErr := db.MarshalDexOfferCreation(meta)
		if mErr != nil {
			return mErr
		}
		tx.DexOfferCreation = raw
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

func (w *Worker) verifyFiatEvidence(ctx context.Context, tx *db.Transaction) error {
	if verifier, ok := w.repo.(fiatEvidenceVerifier); ok {
		return verifier.VerifyFiatArrivalEvidence(ctx, tx)
	}
	_, err := db.ValidateFiatArrivalEvidence(tx)
	return err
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
	if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil && meta.BisqExecution != nil {
		return float64(meta.BisqExecution.SecurityDepositSats) / 1e8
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
	audit := readDepositReturnAudit(tx)
	if audit.Status == "initiated" || audit.Status == "returned" || audit.Status == "needs_review" {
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
	if (audit.Memo != "" && audit.Memo != memo) || (audit.Destination != "" && audit.Destination != destination) {
		return errors.New("deposit return memo or destination changed")
	}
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
		LookupOnly: tx.Dex == db.DexBisq && (audit.Status == "pending" || audit.Attempts > 0),
	})
	if err == nil && (result == nil || result.Method == "" || (tx.Dex == db.DexBisq && strings.TrimSpace(result.TxID) == "")) {
		err = errors.New("missing collateral return receipt")
	}
	if err != nil {
		if latest, reloadErr := w.repo.GetTransaction(tx.ID); reloadErr == nil {
			tx = latest
		}
		_ = updateDepositReturnAudit(tx, func(a *depositReturnAudit) {
			a.LastError = err.Error()
			a.UpdatedAt = time.Now().UTC()
		})
		_ = w.repo.UpdateTransaction(tx)
		// The BTC is already released here, so the cause must not be read as a
		// release that was never sent.
		return fmt.Errorf("return security deposit on %s: %v", exchange, err)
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
		a.Method = result.Method
		a.TxID = result.TxID
	}); err != nil {
		return err
	}
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return fmt.Errorf("persist security-deposit return receipt: %w", err)
	}
	return nil
}

func (w *Worker) markDepositReturnNeedsReview(ctx context.Context, txID uint, failures int, cause error) error {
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
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return err
	}
	if w.notifier != nil {
		meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
		exchange := deriveExchange(tx, meta)
		tradeID := meta.ContractID()
		if tradeID == "" {
			tradeID = fmt.Sprintf("tx %d", txID)
		}
		detail := fmt.Sprintf("Transaction %d on %s. BTC release completed, but security-deposit return failed %d times and was parked for review: %v", txID, exchange, failures, cause)
		if alertErr := w.notifier.NotifyAnomaly(ctx, exchange, tradeID, "Security-deposit return stuck", detail); alertErr != nil {
			log.Printf("dexrelease: tx %d deposit return alert: %v", txID, alertErr)
		}
	}
	return nil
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
	case db.DexPeachBitcoin:
		return "peachbitcoin"
	default:
		return strings.ToLower(string(tx.Dex))
	}
}
