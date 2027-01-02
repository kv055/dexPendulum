package swap

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	lnd "dexTakerController/internal/wallethub"
)

const (
	StatePrepared       = "prepared"
	StateFundingPending = "funding_pending"
	StateFunded         = "funded"
	StateSettled        = "settled"
	StateRefundPending  = "refund_pending"
	StateRefunded       = "refunded"
	StateNeedsReview    = "needs_review"
	// StateClosed means an operator checked the funds and closed the trade.
	StateClosed = "closed"
)

type Prepared struct {
	ID             string
	LockupAddress  string
	InvoiceHash    string
	RescueMaterial string
}
type RemoteStatus struct {
	State      string
	Settled    bool
	Failed     bool
	Refundable bool
}
type Provider interface {
	Quote(context.Context, int64) (Quote, error)
	Create(context.Context, Quote) (Prepared, error)
	Status(context.Context, string) (RemoteStatus, error)
	Refund(context.Context, string) error
}
type Wallet interface {
	PrepareFunding(context.Context, string, uint64, uint64, uint64, time.Time) (*lnd.PreparedFunding, error)
	PublishPreparedFundingWithLabel(context.Context, lnd.PreparedFunding, string, time.Time) error
	ReleasePreparedFunding(context.Context, lnd.PreparedFunding)
}
type Sealer interface{ Seal(string) ([]byte, error) }
type Revalidator func(context.Context, Quote) error

// StuckNotifier is told once per process about a swap that has not reached a
// terminal state within StuckAfter, so an operator can step in.
type StuckNotifier func(ctx context.Context, rec Record, age time.Duration)
type FeeLimitSource func(context.Context) (maxFeeSat, maxFeePPM int64, err error)

// Store persists before every irreversible transition. Implementations must
// atomically authorize at most one lockup per reservation in MarkFundingPending.
type Store interface {
	Reserve(context.Context, string, uint, int64, int64, int64, int64, int64, int64, time.Time) error
	ReleaseReservation(context.Context, string) error
	FinalizeReservation(context.Context, string, time.Time) error
	Create(context.Context, Record, []byte) error
	MarkFundingPending(context.Context, string, string) error
	MarkFunded(context.Context, string, string) error
	SetState(context.Context, string, string) error
	Incomplete(context.Context) ([]Record, error)
}

type Coordinator struct {
	Provider                          Provider
	Wallet                            Wallet
	Store                             Store
	Sealer                            Sealer
	MaxFeeSat, MaxFeePPM, SatPerVByte int64
	FeeLimits                         FeeLimitSource
	Revalidate                        Revalidator
	PollInterval, timeOut             time.Duration
	// StuckAfter is the age after which an unfinished swap is reported via
	// OnStuck (default 1h).
	StuckAfter time.Duration
	OnStuck    StuckNotifier

	// active holds swap IDs currently driven by Execute or a recovery pass,
	// so the background loop never polls or refunds the same swap twice.
	active  sync.Map
	alerted sync.Map
}

func (c *Coordinator) claim(id string) bool {
	_, busy := c.active.LoadOrStore(id, struct{}{})
	return !busy
}
func (c *Coordinator) unclaim(id string) { c.active.Delete(id) }

func (c *Coordinator) Execute(ctx context.Context, reservationID string, tradeID uint, outputSat, requiredOutboundSat, availableOutboundSat, inboundSat, onchainSat int64) (Record, error) {
	return c.ExecuteWithinBudget(ctx, reservationID, tradeID, outputSat, requiredOutboundSat, availableOutboundSat, inboundSat, onchainSat, 0)
}

// ExecuteWithinBudget caps a refreshed quote at the original preview's total
// on-chain cost. Zero means the relay has no prior quote for this shortfall.
func (c *Coordinator) ExecuteWithinBudget(ctx context.Context, reservationID string, tradeID uint, outputSat, requiredOutboundSat, availableOutboundSat, inboundSat, onchainSat, budgetSat int64) (Record, error) {
	if c.Provider == nil || c.Wallet == nil || c.Store == nil || c.Sealer == nil {
		return Record{}, fmt.Errorf("submarine swap execution is not configured")
	}
	// Resume any existing in-flight swap for this exact trade+reservation instead
	// of broadcasting a duplicate Boltz lockup across periodic worker passes.
	incomplete, err := c.Store.Incomplete(ctx)
	if err != nil {
		return Record{}, &ExecutionError{Stage: "lookup", FundsMayHaveMoved: true, Err: fmt.Errorf("cannot exclude a prior swap lockup: %w", err)}
	}
	for i := range incomplete {
		existing := incomplete[i]
		if existing.TradeID != tradeID || existing.ReservationID != reservationID {
			continue
		}
		switch existing.State {
		case StateFunded:
			if !c.claim(existing.ID) {
				return existing, &ExecutionError{Stage: "settlement", FundsMayHaveMoved: true, Pending: true, Err: fmt.Errorf("%w: swap %s already active", ErrSettlementPending, existing.ID)}
			}
			err := c.wait(ctx, &existing)
			c.unclaim(existing.ID)
			if err != nil {
				if existing.State == StateFunded && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
					return existing, &ExecutionError{Stage: "settlement", FundsMayHaveMoved: true, Pending: true, Err: fmt.Errorf("%w: %v", ErrSettlementPending, err)}
				}
				return existing, &ExecutionError{Stage: "settlement", FundsMayHaveMoved: true, Err: err}
			}
			if existing.State == StateRefunded {
				_ = c.Store.ReleaseReservation(context.WithoutCancel(ctx), reservationID)
				return existing, nil
			}
			if err = c.Store.FinalizeReservation(ctx, reservationID, time.Now().Add(15*time.Minute)); err != nil {
				return existing, &ExecutionError{Stage: "reservation_finalize", FundsMayHaveMoved: true, Err: fmt.Errorf("finalize outbound reservation: %w", err)}
			}
			return existing, nil
		default:
			return existing, &ExecutionError{Stage: "settlement", FundsMayHaveMoved: true, Err: fmt.Errorf("existing submarine swap %s is in state %s", existing.ID, existing.State)}
		}
	}
	quote, err := c.Provider.Quote(ctx, outputSat)
	if err != nil {
		return Record{}, fmt.Errorf("get Boltz quote: %w", err)
	}
	maxFeeSat, maxFeePPM := c.MaxFeeSat, c.MaxFeePPM
	if c.FeeLimits != nil {
		maxFeeSat, maxFeePPM, err = c.FeeLimits(ctx)
		if err != nil {
			return Record{}, fmt.Errorf("load swap fee limits: %w", err)
		}
	}
	if err = quote.Validate(time.Now(), maxFeeSat, maxFeePPM); err != nil {
		return Record{}, err
	}
	if quote.LightningOutputSat != outputSat || quote.FundingTxFeeSat <= 0 || quote.LockupAmountSat-outputSat != quote.ServiceFeeSat+quote.MinerFeeSat {
		return Record{}, fmt.Errorf("swap quote does not match requested output or itemized fees")
	}
	if budgetSat < 0 || (budgetSat > 0 && quote.LockupAmountSat+quote.FundingTxFeeSat > budgetSat) {
		return Record{}, fmt.Errorf("swap exceeds previewed lockup and funding budget")
	}
	if inboundSat < outputSat {
		return Record{}, fmt.Errorf("insufficient reserved inbound liquidity")
	}
	if onchainSat < quote.LockupAmountSat+quote.FundingTxFeeSat {
		return Record{}, fmt.Errorf("insufficient confirmed on-chain balance")
	}
	if requiredOutboundSat < outputSat || availableOutboundSat+outputSat < requiredOutboundSat {
		return Record{}, fmt.Errorf("swap output does not cover required outbound liquidity")
	}
	reservationExpires := quote.ExpiresAt
	if minimum := time.Now().Add(45 * time.Minute); reservationExpires.Before(minimum) {
		reservationExpires = minimum
	}
	if err = c.Store.Reserve(ctx, reservationID, tradeID, requiredOutboundSat, outputSat, quote.LockupAmountSat+quote.FundingTxFeeSat, availableOutboundSat+outputSat, inboundSat, onchainSat, reservationExpires); err != nil {
		return Record{}, err
	}
	keepReservation := false
	defer func() {
		if !keepReservation {
			_ = c.Store.ReleaseReservation(context.WithoutCancel(ctx), reservationID)
		}
	}()
	if c.Revalidate != nil {
		if err = c.Revalidate(ctx, quote); err != nil {
			return Record{}, fmt.Errorf("swap revalidation failed: %w", err)
		}
	}
	prepared, err := c.Provider.Create(ctx, quote)
	if err != nil {
		return Record{}, fmt.Errorf("create Boltz swap: %w", err)
	}
	if prepared.ID == "" || prepared.LockupAddress == "" {
		return Record{}, fmt.Errorf("boltz returned incomplete swap")
	}
	sealed, err := c.Sealer.Seal(prepared.RescueMaterial)
	if err != nil {
		return Record{}, fmt.Errorf("encrypt Boltz rescue material: %w", err)
	}
	rate := quote.FundingSatPerVByte
	if rate <= 0 {
		rate = c.SatPerVByte
	}
	if rate <= 0 {
		rate = DefaultSatPerVByte
	}
	funding, err := c.Wallet.PrepareFunding(ctx, prepared.LockupAddress, uint64(quote.LockupAmountSat), uint64(quote.FundingTxFeeSat), uint64(rate), quote.ExpiresAt)
	if err != nil {
		return Record{}, fmt.Errorf("prepare Boltz lockup: %w", err)
	}
	if funding == nil {
		return Record{}, fmt.Errorf("missing prepared Boltz lockup")
	}
	publishAttempted := false
	defer func() {
		if !publishAttempted {
			c.Wallet.ReleasePreparedFunding(ctx, *funding)
		}
	}()
	if funding.TxID == "" || funding.RawTx == "" || funding.Address != prepared.LockupAddress || funding.AmountSats != uint64(quote.LockupAmountSat) || funding.FeeSats == 0 || funding.FeeSats > uint64(quote.FundingTxFeeSat) {
		return Record{}, fmt.Errorf("prepared Boltz lockup does not match destination, amount or funding fee budget")
	}
	quote.FundingTxFeeSat = int64(funding.FeeSats)
	now := time.Now().UTC()
	if err := quote.Validate(now, maxFeeSat, maxFeePPM); err != nil {
		return Record{}, err
	}
	rec := Record{ID: prepared.ID, ReservationID: reservationID, TradeID: tradeID, Strategy: StrategySubmarineSwap, State: StatePrepared, LightningOutputSat: quote.LightningOutputSat, LockupAmountSat: quote.LockupAmountSat, InvoiceHash: prepared.InvoiceHash, ServiceFeeSat: quote.ServiceFeeSat, MinerFeeSat: quote.MinerFeeSat + quote.FundingTxFeeSat, QuoteExpiresAt: quote.ExpiresAt, CreatedAt: now, UpdatedAt: now}
	if !c.claim(prepared.ID) {
		keepReservation = true
		return rec, &ExecutionError{Stage: "prepare", FundsMayHaveMoved: true, Err: fmt.Errorf("swap %s already active", prepared.ID)}
	}
	defer c.unclaim(prepared.ID)
	if err = c.Store.Create(ctx, rec, sealed); err != nil {
		return Record{}, err
	}
	if c.Revalidate != nil {
		if err = c.Revalidate(ctx, quote); err != nil {
			return rec, fmt.Errorf("swap funding revalidation failed: %w", err)
		}
	}
	// A conflicting worker may already own the lockup. Never release its
	// reservation on a failed or ambiguous funding claim.
	keepReservation = true
	if err = c.Store.MarkFundingPending(ctx, prepared.ID, funding.TxID); err != nil {
		return rec, &ExecutionError{Stage: "funding_claim", FundsMayHaveMoved: true, Err: fmt.Errorf("claim swap funding: %w", err)}
	}
	rec.State = StateFundingPending
	rec.LockupTxID = funding.TxID
	publishAttempted = true
	err = c.Wallet.PublishPreparedFundingWithLabel(ctx, *funding, "boltz-lockup", quote.ExpiresAt)
	// The wallet may already have published. Finish recording its result even during shutdown.
	receiptCtx, cancelReceipt := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelReceipt()
	if err != nil {
		rec.State = StateNeedsReview
		if saveErr := c.Store.SetState(receiptCtx, prepared.ID, StateNeedsReview); saveErr != nil {
			err = errors.Join(err, saveErr)
		}
		return rec, &ExecutionError{Stage: "lockup_broadcast", FundsMayHaveMoved: true, Err: fmt.Errorf("fund Boltz lockup: %w", err)}
	}
	err = c.Store.MarkFunded(receiptCtx, prepared.ID, funding.TxID)
	cancelReceipt()
	if err != nil {
		return rec, &ExecutionError{Stage: "funding_receipt", FundsMayHaveMoved: true, Err: err}
	}
	rec.State = StateFunded

	if err = c.wait(ctx, &rec); err != nil {
		if rec.State == StateFunded && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return rec, &ExecutionError{Stage: "settlement", FundsMayHaveMoved: true, Pending: true, Err: fmt.Errorf("%w: %v", ErrSettlementPending, err)}
		}
		return rec, &ExecutionError{Stage: "settlement", FundsMayHaveMoved: true, Err: err}
	}
	if rec.State == StateRefunded {
		keepReservation = false
		return rec, nil
	}
	if err = c.Store.FinalizeReservation(ctx, reservationID, time.Now().Add(15*time.Minute)); err != nil {
		return rec, &ExecutionError{Stage: "reservation_finalize", FundsMayHaveMoved: true, Err: fmt.Errorf("finalize outbound reservation: %w", err)}
	}
	return rec, nil
}

func (c *Coordinator) Release(ctx context.Context, reservationID string) error {
	if c.Store == nil {
		return nil
	}
	return c.Store.ReleaseReservation(ctx, reservationID)
}

// ReserveOutbound protects an already-sufficient Lightning balance from being
// reused by another trade while the caller takes and pays the DEX offer.
func (c *Coordinator) ReserveOutbound(ctx context.Context, reservationID string, tradeID uint, requiredSat, availableSat int64, expiresAt time.Time) error {
	if c.Store == nil {
		return fmt.Errorf("liquidity reservation store is not configured")
	}
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(15 * time.Minute)
	}
	return c.Store.Reserve(ctx, reservationID, tradeID, requiredSat, 0, 0, availableSat, 0, 0, expiresAt)
}

// step polls Boltz once and applies any terminal transition. done reports
// that the swap reached settled or refunded.
func (c *Coordinator) step(ctx context.Context, rec *Record) (done bool, err error) {
	status, err := c.Provider.Status(ctx, rec.ID)
	if err != nil {
		return false, nil // transient; the caller polls again
	}
	if status.Settled {
		rec.State = StateSettled
		return true, c.Store.SetState(ctx, rec.ID, StateSettled)
	}
	if !status.Failed {
		return false, nil
	}
	if rec.State != StateRefundPending {
		if setErr := c.Store.SetState(ctx, rec.ID, StateRefundPending); setErr != nil {
			return false, setErr
		}
		rec.State = StateRefundPending
	}
	if !status.Refundable {
		// Boltz says the lockup was already refunded, but that does not prove
		// the coins reached this wallet; leave it pending for the operator.
		return false, fmt.Errorf("boltz swap %s reports %s; verify the refund manually", rec.ID, status.State)
	}
	if refundErr := c.Provider.Refund(ctx, rec.ID); refundErr != nil {
		return false, fmt.Errorf("boltz swap %s failed; refund pending: %w", rec.ID, refundErr)
	}
	rec.State = StateRefunded
	return true, c.Store.SetState(ctx, rec.ID, StateRefunded)
}

func (c *Coordinator) wait(ctx context.Context, rec *Record) error {
	interval := c.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	timeout := c.timeOut
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		done, err := c.step(ctx, rec)
		if done || err != nil {
			// A refund error ends this wait; the periodic recovery pass
			// retries it, so a failed refund is never abandoned.
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("boltz swap %s settlement timed out; background recovery continues", rec.ID)
		case <-ticker.C:
		}
	}
}

// Recover makes one pass over persisted unfinished swaps: it checks each once,
// settles or refunds what it can, and reports swaps stuck for too long. It
// never quotes, creates or funds a swap, and one failing swap does not stop
// the others.
func (c *Coordinator) Recover(ctx context.Context) error {
	if c.Store == nil || c.Provider == nil {
		return nil
	}
	rows, err := c.Store.Incomplete(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for i := range rows {
		rec := &rows[i]
		c.reportIfStuck(ctx, *rec)
		if rec.State != StateFunded && rec.State != StateRefundPending {
			continue // needs_review: funds state unknown, operator only
		}
		if !c.claim(rec.ID) {
			continue // Execute is already driving it
		}
		done, stepErr := c.step(ctx, rec)
		if stepErr == nil && done && rec.ReservationID != "" {
			if rec.State == StateSettled {
				stepErr = c.Store.FinalizeReservation(ctx, rec.ReservationID, time.Now().Add(15*time.Minute))
			} else if rec.State == StateRefunded {
				stepErr = c.Store.ReleaseReservation(ctx, rec.ReservationID)
			}
		}
		c.unclaim(rec.ID)
		if stepErr != nil {
			errs = append(errs, stepErr)
		}
	}
	return errors.Join(errs...)
}

func (c *Coordinator) reportIfStuck(ctx context.Context, rec Record) {
	if c.OnStuck == nil {
		return
	}
	after := c.StuckAfter
	if after <= 0 {
		after = time.Hour
	}
	since := rec.CreatedAt
	if since.IsZero() {
		return
	}
	age := time.Since(since)
	if age < after {
		return
	}
	if _, already := c.alerted.LoadOrStore(rec.ID, struct{}{}); already {
		return
	}
	c.OnStuck(ctx, rec, age)
}

// RunRecovery repeats Recover until ctx ends, so swaps that timed out in
// Execute or whose refund failed are retried without a restart.
func (c *Coordinator) RunRecovery(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := c.Recover(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Boltz swap recovery: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
