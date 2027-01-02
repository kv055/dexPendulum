package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

type roboJobStore interface {
	FirstSpendGate
	AdmitRoboSats(context.Context, string, json.RawMessage, *robosats.Session) (uint, error)
	LoadExecutionQuote(context.Context, string) (*db.ExecutionQuote, error)
	RoboSatsJobs(context.Context) ([]db.RoboSatsJob, error)
	SetRoboSatsJob(context.Context, uint, string, string) error
	AbortUnspentRoboSats(context.Context, uint, string) error
	LockRoboSatsExecution(context.Context, uint) (func(), error)
}

type roboPreparer interface {
	PrepareRoboSats(context.Context, dexaccount.OfferInput) (*robosats.Session, error)
	QuoteRoboSats(context.Context, robosats.QuoteInput) (*robosats.NativeTerms, error)
}

var errRoboSettlementMismatch = errors.New("RoboSats settlement needs review")
var errRoboPreparationUnspent = errors.New("RoboSats preparation stopped before submission")
var errRoboPreparedQuote = errors.New("RoboSats prepared job requires quote review")
var errRoboQuoteExpired = errors.New("RoboSats quote expired before execution started")

// This in-memory deadline covers the initial worker pass. Recovered
// hedgeless jobs separately validate the bound quote before a new bond.
func (o Order) roboQuoteExpired() bool {
	return !o.roboStartBefore.IsZero() && !time.Now().Before(o.roboStartBefore)
}

// Recheck after slow preflight, while the caller still owns the execution lock.
func (tf *TradeFlow) checkRoboStart(ctx context.Context, order Order) error {
	if order.roboStartBefore.IsZero() {
		return nil
	}
	if order.roboQuoteExpired() {
		return errRoboQuoteExpired
	}
	if err := tf.checkRoboFirstSpend(ctx, order); err != nil {
		return fmt.Errorf("%w: %w", errRoboPreparationUnspent, err)
	}
	// Gate queries can themselves outlive the quote.
	if order.roboQuoteExpired() {
		return errRoboQuoteExpired
	}
	return nil
}

func (tf *TradeFlow) checkRoboFirstSpend(ctx context.Context, order Order) error {
	gate, ok := tf.store.(FirstSpendGate)
	if !ok || !tf.roboWorkerEnabled {
		return robosats.ErrDisabled()
	}
	return CheckFirstSpend(ctx, gate, order)
}

func roboStartDeadline(q *db.ExecutionQuote, order Order, now time.Time) (time.Time, error) {
	if q == nil || !isRoboOrder(order) || q.ID != order.QuoteID || q.TransactionID != order.TransactionID ||
		q.Exchange != "robosats" || q.OfferID != order.OfferID || q.CoordinatorID == "" ||
		q.CoordinatorID != stringFromOfferJSON(order.SelectedOffer, "venue_coordinator_id") ||
		q.Route == nil || order.ResolvedRoute == nil || *q.Route != *order.ResolvedRoute {
		return time.Time{}, errors.New("queued RoboSats job does not match its bound quote")
	}
	resolved, err := time.Parse(time.RFC3339Nano, q.Route.ResolvedAt)
	if err != nil || resolved.After(now.Add(5*time.Second)) {
		return time.Time{}, errors.New("invalid RoboSats route timestamp")
	}
	deadline := q.ExpiresAt
	if routeExpiry := resolved.Add(time.Minute); routeExpiry.Before(deadline) {
		deadline = routeExpiry
	}
	if !now.Before(deadline) {
		return time.Time{}, errRoboQuoteExpired
	}
	return deadline, nil
}

// WithRoboSats installs one durable owner for both funding modes. Admission is
// disabled unless its worker is enabled; recovery is independent of the new-trade gate.
func (tf *TradeFlow) WithRoboSats(c *robosats.Coordinator, workerEnabled bool, relay, chat func(context.Context, *db.Transaction) error) *TradeFlow {
	tf.robo, tf.roboWorkerEnabled, tf.roboRelay, tf.roboChat = c, workerEnabled, relay, chat
	return tf
}

func (tf *TradeFlow) QuoteRoboSats(ctx context.Context, input robosats.QuoteInput) (*robosats.NativeTerms, error) {
	p, ok := tf.hedgelessDEX.(roboPreparer)
	if !ok || !tf.roboWorkerEnabled {
		return nil, robosats.ErrDisabled()
	}
	return p.QuoteRoboSats(ctx, input)
}

// A numeric order ID alone cannot identify the transaction to prepare.
func matchesRoboSatsAdmission(existing *db.Transaction, order Order) bool {
	if existing == nil || !isRoboOrder(order) || existing.Status != db.StatusTransactionNeedsReview ||
		existing.Dex != db.DexRoboSats || existing.DexOfferID != order.OfferID {
		return false
	}
	if existing.TransactionComplete || existing.CexBitcoinAmount != 0 || len(existing.CexTransactionDetails) != 0 ||
		len(existing.CexToDexWithdrawalTxDetails) != 0 || len(existing.CexCounterPositionOpenDetails) != 0 {
		return false
	}
	meta, err := db.ParseDexOfferCreation(existing.DexOfferCreation)
	if err != nil {
		return false
	}
	if meta.TradeflowAt != nil || len(meta.HedgeAttempts) != 0 || len(meta.Execution) != 0 {
		return false
	}
	coordinator := stringFromOfferJSON(meta.SelectedOffer, "venue_coordinator_id")
	return coordinator != "" && coordinator == stringFromOfferJSON(order.SelectedOffer, "venue_coordinator_id") &&
		stringFromOfferJSON(meta.SelectedOffer, "quote_id") == order.QuoteID
}

func (tf *TradeFlow) AdmitRoboSats(ctx context.Context, order Order) (uint, error) {
	repo, ok := tf.store.(roboJobStore)
	if !ok {
		return 0, fmt.Errorf("RoboSats durable repository is unavailable")
	}
	// Check binding before any live preflight: a retry of an admitted quote only
	// returns its transaction, even if the robot is now busy or execution disabled.
	q, err := repo.LoadExecutionQuote(ctx, order.QuoteID)
	if err != nil {
		return 0, err
	}
	if q.TransactionID > 0 {
		return q.TransactionID, nil
	}
	if !tf.roboWorkerEnabled || tf.robo == nil || !tf.robo.Enabled {
		return 0, robosats.ErrDisabled()
	}
	if q.CoordinatorID == "" || q.CoordinatorID != stringFromOfferJSON(order.SelectedOffer, "venue_coordinator_id") {
		return 0, RouteProblem("RoboSats coordinator does not match the confirmed quote")
	}
	if order.Dex != "robosats" || order.MarketSide != "bid" || order.TransactionID != 0 || q.Exchange != "robosats" || q.OfferID != order.OfferID || q.Route == nil {
		return 0, RouteProblem("RoboSats admission requires an unbound bid quote (dex=%q side=%q tx=%d quote_exchange=%q quote_offer=%q offer=%q has_route=%t)",
			order.Dex, order.MarketSide, order.TransactionID, q.Exchange, q.OfferID, order.OfferID, q.Route != nil)
	}
	if err := validate(order); err != nil {
		return 0, err
	}
	if err := tf.requireCapabilities(ctx, order); err != nil {
		return 0, err
	}
	unlock, err := BeginTrade(ctx, tf.store, order)
	if err != nil {
		return 0, err
	}
	defer unlock()
	ctx, err = tf.bindSpot(ctx, &order)
	if err != nil {
		return 0, err
	}
	if err := tf.pinFiatAccount(ctx, &order); err != nil {
		return 0, err
	}
	p, ok := tf.hedgelessDEX.(roboPreparer)
	if !ok {
		return 0, robosats.ErrDisabled()
	}
	s, err := p.PrepareRoboSats(ctx, robosatsOfferInput(order, 0))
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(order)
	if err != nil {
		return 0, err
	}
	return repo.AdmitRoboSats(ctx, q.ID, raw, s)
}

func (tf *TradeFlow) RunRoboSatsWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		tf.runRoboSatsOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (tf *TradeFlow) runRoboSatsOnce(ctx context.Context) {
	repo, ok := tf.store.(roboJobStore)
	if !ok || tf.robo == nil {
		return
	}
	jobs, err := repo.RoboSatsJobs(ctx)
	if err != nil {
		slog.Error("RoboSats jobs unavailable", "err", err)
		return
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		// A bounded pass survives HTTP disconnects while giving LND's 75s
		// HoldPayment router attempt room to complete without premature timeout.
		// Coordinator payments recover by hash and Boltz swaps resume next pass.
		pass, cancel := context.WithTimeout(ctx, 95*time.Second)
		err := tf.runRoboSatsJob(pass, repo, job)
		cancel()
		if err != nil {
			slog.Warn("RoboSats execution waiting", "transaction_id", job.TransactionID, "err", err)
		}
	}
}

func (tf *TradeFlow) withExecutionLock(ctx context.Context, fn func() error) error {
	release, err := tf.store.LockExecution(ctx)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

func isRoboSatsPreFundedStatus(status db.TransactionStatus) bool {
	switch status {
	case db.StatusTransactionNeedsReview,
		db.StatusHedgelessTradeStarted, db.StatusHedgelessFundingInitiated,
		db.StatusCexTradeflowStarted, db.StatusCexTradeflowNeedsReview,
		db.StatusHedgeFailedNeedsReview, db.StatusCexTradeSuccessful,
		db.StatusCexCryptoWithdrawalInitiated, db.StatusCexCryptoWithdrawalArrived:
		return true
	default:
		return false
	}
}

func (tf *TradeFlow) runRoboSatsJob(ctx context.Context, repo roboJobStore, job db.RoboSatsJob) error {
	unlock, err := repo.LockRoboSatsExecution(ctx, job.TransactionID)
	if err != nil {
		return err
	}
	defer unlock()
	reloadJob := func() (db.RoboSatsJob, bool, error) {
		jobs, listErr := repo.RoboSatsJobs(ctx)
		if listErr != nil {
			return db.RoboSatsJob{}, false, listErr
		}
		for _, current := range jobs {
			if current.TransactionID == job.TransactionID {
				return current, true, nil
			}
		}
		return db.RoboSatsJob{}, false, nil
	}
	// Reload under the per-trade lock: another process may have finished a queued
	// job after this process listed it. Never use the stale queue snapshot.
	currentJob, found, err := reloadJob()
	if err != nil || !found {
		return err
	}
	job = currentJob
	var order Order
	if err := json.Unmarshal(job.OrderData, &order); err != nil {
		return err
	}
	order.TransactionID = job.TransactionID
	tx, err := tf.store.GetTransaction(job.TransactionID)
	if err != nil {
		return err
	}
	complete := func() error {
		err := tf.completeRoboSats(ctx, tx)
		if errors.Is(err, errRoboSettlementMismatch) && (job.State != "needs_review" || job.LastError != err.Error()) {
			return errors.Join(err, repo.SetRoboSatsJob(ctx, tx.ID, "needs_review", err.Error()))
		}
		return err
	}
	if tx.TransactionComplete {
		return complete()
	}

	if tx.Status == db.StatusTransactionNeedsReview && db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) && len(tx.DexFiatArrival) == 0 {
		// RoboSats ended the trade, and the healthcheck handed it to the operator, who
		// can close it only once this job has stopped.
		if job.State == "needs_review" {
			return nil
		}
		reason := "RoboSats ended the trade"
		if tx.StatusReason != nil && *tx.StatusReason != "" {
			reason = *tx.StatusReason
		}
		return repo.SetRoboSatsJob(ctx, tx.ID, "needs_review", reason)
	}

	var stepErr error
	var parked, becameComplete bool
	if job.State == "queued" || (job.State != "needs_review" && isRoboSatsPreFundedStatus(tx.Status)) {
		lockErr := tf.withExecutionLock(ctx, func() error {
			// Re-verify under the global financial lock before moving funds.
			latestJob, stillActive, reloadErr := reloadJob()
			if reloadErr != nil || !stillActive {
				parked = !stillActive
				return reloadErr
			}
			job = latestJob
			latestTx, getErr := tf.store.GetTransaction(job.TransactionID)
			if getErr != nil {
				return getErr
			}
			tx = latestTx
			if tx.TransactionComplete {
				becameComplete = true
				return nil
			}
			park := func(reason string) error {
				if err := mutateRow(tf.store, tx.ID, func(t *db.Transaction) { t.SetStatus(db.StatusTransactionNeedsReview, reason) }); err != nil {
					return err
				}
				if err := repo.SetRoboSatsJob(ctx, tx.ID, "needs_review", reason); err != nil {
					return err
				}
				tf.notifyNeedsReview(tx.ID, "robosats", string(db.StatusTransactionNeedsReview), "RoboSats job parked for manual review", reason)
				parked = true
				return nil
			}
			// abort needs proof that nothing was spent.
			abort := func(cause error) error {
				parked = true
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				return repo.AbortUnspentRoboSats(cleanup, tx.ID, cause.Error())
			}
			// stopped hands over a trade that the exchange steps saved for review.
			// They already told the operator.
			stopped := func() error {
				row, err := tf.store.GetTransaction(tx.ID)
				if err != nil {
					return err
				}
				reason := "exchange step needs review"
				if row.StatusReason != nil && *row.StatusReason != "" {
					reason = *row.StatusReason
				}
				parked = true
				return repo.SetRoboSatsJob(ctx, tx.ID, "needs_review", reason)
			}
			if job.State == "queued" {
				q, loadErr := repo.LoadExecutionQuote(ctx, order.QuoteID)
				if loadErr != nil {
					return loadErr
				}
				deadline, checkErr := roboStartDeadline(q, order, time.Now())
				if errors.Is(checkErr, errRoboQuoteExpired) {
					return abort(checkErr)
				}
				if checkErr != nil {
					return park(checkErr.Error())
				}
				if !tf.roboWorkerEnabled {
					parked = true
					return nil
				}
				if err := CheckFirstSpend(ctx, repo, order); err != nil {
					return err
				}
				order.roboStartBefore = deadline
				if err := repo.SetRoboSatsJob(ctx, tx.ID, "running", ""); err != nil {
					return err
				}
				_, stepErr = tf.run(ctx, order, true)
				if errors.Is(stepErr, errRoboPreparedQuote) {
					return park(stepErr.Error())
				}
				if errors.Is(stepErr, errRoboQuoteExpired) || errors.Is(stepErr, errRoboPreparationUnspent) || (order.TradeMode != cexaccount.TradeModeHedgelessDoubleCollateral && errors.Is(stepErr, cexaccount.ErrNothingBought)) {
					return abort(stepErr)
				}
				if _, stop := NeedsOperator(stepErr); stop {
					return stopped()
				}
				if stepErr != nil {
					fresh, err := tf.store.GetTransaction(tx.ID)
					if err != nil {
						return err
					}
					if matchesRoboSatsAdmission(fresh, order) {
						return abort(stepErr)
					}
					if fresh.Status == db.StatusLiquidityPreparationNeedsReview {
						parked = true
						return repo.SetRoboSatsJob(ctx, tx.ID, "needs_review", stepErr.Error())
					}
				}
			} else if job.State != "needs_review" {
				switch tx.Status {
				case db.StatusTransactionNeedsReview:
					if len(tx.DexFiatArrival) > 0 && tx.StatusReason != nil {
						return park(*tx.StatusReason) // The release worker parked a paid trade.
					}
					return park("worker stopped before preparation completed; inspect before restarting")
				case db.StatusHedgelessTradeStarted, db.StatusHedgelessFundingInitiated:
					session, loadErr := tf.robo.Progress(ctx, uint64(tx.ID))
					if loadErr != nil {
						return loadErr
					}
					if session == nil || !session.PreparationComplete {
						return park("liquidity preparation was interrupted; reconcile its outcome before resuming")
					}
					_, stepErr = tf.resumeRoboSatsHedgeless(ctx, tx.ID, order)
					if errors.Is(stepErr, errRoboPreparedQuote) {
						return park(stepErr.Error())
					}
				case db.StatusCexTradeflowStarted, db.StatusCexTradeSuccessful:
					stepErr = tf.resumeExchangeSteps(ctx, tx)
					if errors.Is(stepErr, cexaccount.ErrNothingBought) {
						return abort(stepErr)
					}
					if _, stop := NeedsOperator(stepErr); stop {
						return stopped()
					}
				case db.StatusCexTradeflowNeedsReview, db.StatusHedgeFailedNeedsReview:
					return stopped()
				case db.StatusCexCryptoWithdrawalInitiated, db.StatusCexCryptoWithdrawalArrived:
					if tf.roboRelay == nil {
						return fmt.Errorf("RoboSats relay unavailable")
					}
					stepErr = tf.roboRelay(ctx, tx)
				}
			}
			return nil
		})
		if lockErr != nil {
			return lockErr
		}
		if parked {
			return nil
		}
		if becameComplete {
			return complete()
		}
	}

	// Persist diagnostics with a fresh context even when this pass timed out.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s, loadErr := tf.robo.Progress(cleanup, uint64(tx.ID))
	if loadErr != nil {
		return loadErr
	}
	if s == nil {
		return fmt.Errorf("RoboSats admitted identity is missing")
	}
	if s.Phase == robosats.PhaseNeedsReview && job.State != "needs_review" {
		if e := tf.withExecutionLock(cleanup, func() error {
			if e := repo.SetRoboSatsJob(cleanup, tx.ID, "needs_review", s.LastError); e != nil {
				return e
			}
			return mutateRow(tf.store, tx.ID, func(t *db.Transaction) { t.SetStatus(db.StatusDexTakenFundingNeedsReview, s.LastError) })
		}); e != nil {
			return e
		}
		tf.notifyNeedsReview(tx.ID, "robosats", string(db.StatusDexTakenFundingNeedsReview), "RoboSats escrow/funding parked for manual review", s.LastError)
	}
	if stepErr != nil && s.Phase != robosats.PhaseNeedsReview {
		_ = repo.SetRoboSatsJob(cleanup, tx.ID, "running", stepErr.Error())
	}
	if s.Funded {
		fresh, e := tf.store.GetTransaction(tx.ID)
		if e != nil {
			return e
		}
		// Run Tor chat OUTSIDE the global execution lock so slow onion round-trips
		// never block release, healthcheck, or wallet actions. Chat failure must
		// never undo escrow confirmation or restart funding.
		if tf.roboChat != nil && ctx.Err() == nil {
			if e = tf.roboChat(ctx, fresh); e != nil {
				slog.Warn("RoboSats chat pending", "transaction_id", tx.ID, "err", e)
			}
		}
		if fresh.TradeMode == cexaccount.TradeModeHedgelessDoubleCollateral &&
			fresh.BTCPoolRefillStatus != refillRestored &&
			fresh.BTCPoolRefillStatus != refillNeedsReview &&
			ctx.Err() == nil {
			if e = tf.withExecutionLock(ctx, func() error {
				reloaded, getErr := tf.store.GetTransaction(tx.ID)
				if getErr != nil {
					return getErr
				}
				if reloaded.BTCPoolRefillStatus == refillRestored || reloaded.BTCPoolRefillStatus == refillNeedsReview {
					return nil
				}
				return tf.advanceRefill(ctx, reloaded)
			}); e != nil {
				return e
			}
		}
	}
	return stepErr
}

func (tf *TradeFlow) markRoboSatsPrepared(ctx context.Context, id uint, swapSettled bool) error {
	if tf.robo == nil {
		return fmt.Errorf("RoboSats coordinator unavailable")
	}
	unlock, err := tf.robo.Store.LockRoboSats(ctx, uint64(id))
	if err != nil {
		return err
	}
	defer unlock()
	s, err := tf.robo.Progress(ctx, uint64(id))
	if err != nil {
		return err
	}
	if s == nil {
		return fmt.Errorf("RoboSats session unavailable")
	}
	s.PreparationComplete = true
	s.PreparationSwapSettled = swapSettled
	return tf.robo.Store.SaveRoboSatsSession(ctx, s)
}

func (tf *TradeFlow) resumeRoboSatsHedgeless(ctx context.Context, id uint, order Order) (*Result, error) {
	if tf.robo == nil {
		return nil, fmt.Errorf("RoboSats coordinator unavailable")
	}
	s, err := tf.robo.Progress(ctx, uint64(id))
	if err != nil {
		return nil, err
	}
	if s == nil || !s.PreparationComplete {
		return nil, fmt.Errorf("RoboSats liquidity preparation needs reconciliation")
	}
	// A settled swap has already committed capital. Otherwise preparation
	// alone does not authorize spending after a restart. Reconcile any
	// attempted bond by hash before applying the guard to a new send.
	swapSettled := s.PreparationSwapSettled
	guard := func(ctx context.Context) error {
		if swapSettled {
			return tf.checkRoboFirstSpend(ctx, order)
		}
		repo, ok := tf.store.(roboJobStore)
		if !ok {
			return errors.New("RoboSats quote store unavailable")
		}
		q, err := repo.LoadExecutionQuote(ctx, order.QuoteID)
		if err != nil {
			return err
		}
		if err := tf.checkRoboFirstSpend(ctx, order); err != nil {
			return err
		}
		if _, err := roboStartDeadline(q, order, time.Now()); err != nil {
			// Preparation is durable. Preserve reservations for review even
			// when the worker cannot prove whether earlier calls succeeded.
			return fmt.Errorf("%w: %v", errRoboPreparedQuote, err)
		}
		return nil
	}
	if s.Phase == robosats.PhaseCreated && !s.Funded && len(s.Payments) == 0 {
		if err := guard(ctx); err != nil {
			return nil, err
		}
	}
	ctx = robosats.WithBondGuard(ctx, guard)
	taken, err := tf.hedgelessDEX.Take(ctx, robosatsOfferInput(order, id))
	if err != nil {
		return nil, err
	}
	if taken == nil || taken.Execution["robosats_funded"] != true {
		return nil, fmt.Errorf("RoboSats escrow not confirmed")
	}
	s, err = tf.robo.Progress(ctx, uint64(id))
	if err != nil {
		return nil, err
	}
	if s == nil || s.Payments["escrow"] == nil {
		return nil, fmt.Errorf("RoboSats escrow receipt missing")
	}
	p := s.Payments["escrow"]
	funding := &DEXFundingResult{Exchange: "robosats", Method: "lightning", AmountBTC: float64(p.AmountSat) / 1e8, PaymentHash: p.Hash, Status: "funded"}
	// Commit the DEX receipt before any refill intent. A crash here resumes the
	// refill state, never the original CEX tradeflow or a second DEX payment.
	if err := recordHedgelessDEXTaken(tf.store, id, order, funding, taken.Execution); err != nil {
		return nil, err
	}
	tx, err := tf.store.GetTransaction(id)
	if err != nil {
		return nil, err
	}
	if err := tf.advanceRefill(ctx, tx); err != nil {
		return nil, err
	}
	return &Result{TradeMode: order.TradeMode, TransactionID: id, DEXFunding: funding}, nil
}

func isRoboOrder(order Order) bool {
	return order.QuoteID != "" && strings.EqualFold(order.Dex, "robosats")
}

func (tf *TradeFlow) completeRoboSats(ctx context.Context, tx *db.Transaction) error {
	if tx.TradeMode == cexaccount.TradeModeHedgelessDoubleCollateral && tx.BTCPoolRefillStatus != refillRestored {
		return tf.withExecutionLock(ctx, func() error {
			fresh, err := tf.store.GetTransaction(tx.ID)
			if err != nil {
				return err
			}
			if fresh.BTCPoolRefillStatus == refillRestored {
				return nil
			}
			return tf.advanceRefill(ctx, fresh)
		})
	}
	// Perform read-only Tor and LND checks outside LockExecution so slow onion
	// round-trips never starve release, healthcheck, or wallet endpoints.
	s, err := tf.robo.Progress(ctx, uint64(tx.ID))
	if err != nil {
		return err
	}
	review := func(reason string) error {
		tf.notifyNeedsReview(tx.ID, "robosats", "hold_reconciliation", "RoboSats settlement needs review", reason)
		return fmt.Errorf("%w: %s", errRoboSettlementMismatch, reason)
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil || s == nil || !s.Funded || !tx.TransactionComplete || tx.Status != db.StatusDexPositionReleased ||
		s.Request.RequestID != uint64(tx.ID) || s.TradeRef() != meta.ContractID() || tf.robo.Wallet == nil {
		return review("completion requires the original funded and released session")
	}
	escrow, bond := s.Payments["escrow"], s.Payments["bond"]
	if len(s.Payments) != 2 || escrow == nil || bond == nil || escrow.Hash == "" || bond.Hash == "" ||
		strings.EqualFold(escrow.Hash, bond.Hash) || escrow.Hash != dexaccount.StringField(meta.Execution, "payment_hash") {
		return review("missing or inconsistent hold payment hashes")
	}
	api, err := tf.robo.SessionAPI(ctx, s)
	if err != nil {
		return err
	}
	robot, err := api.GetRobot(ctx)
	if err != nil {
		return err
	}
	active := fmt.Sprint(robot["active_order_id"])
	if active != "<nil>" && active != "" && active != "0" {
		return fmt.Errorf("RoboSats robot still has active order #%s; the trade completes once that order is finished or cancelled in RoboSats", active)
	}
	// A successful sale collects the escrow and cancels the refundable bond.
	for _, purpose := range []string{"escrow", "bond"} {
		payment := s.Payments[purpose]
		if payment.Purpose != purpose || !payment.Submitted || payment.Status != "IN_FLIGHT" {
			return review("missing original held " + purpose)
		}
		status, err := tf.robo.Wallet.TrackHoldPayment(ctx, payment.Hash)
		if err != nil {
			return err
		}
		if status == "IN_FLIGHT" {
			return fmt.Errorf("RoboSats %s hold has not resolved", purpose)
		}
		if (purpose == "escrow" && status != "SUCCEEDED") || (purpose == "bond" && status != "FAILED") {
			return review(fmt.Sprintf("unexpected %s payment outcome %q", purpose, status))
		}
	}
	repo, ok := tf.store.(interface {
		CompleteRoboSats(context.Context, uint) error
	})
	if !ok {
		return fmt.Errorf("RoboSats completion repository unavailable")
	}
	if err := tf.withExecutionLock(ctx, func() error {
		return repo.CompleteRoboSats(ctx, tx.ID)
	}); err != nil {
		return err
	}
	if tf.liquidity != nil {
		_ = tf.liquidity.Release(context.WithoutCancel(ctx), fmt.Sprintf("relay-trade-%d", tx.ID))
	}
	return nil
}
