package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/cex"
	"dexTakerController/internal/pretrade"
)

// This file is what a trade without a hedge adds to exchange_steps.go. It decides how
// much BTC to buy back, buys it in as many orders as it takes, and keeps its own record
// (the "refill"), because the sale on the DEX goes on meanwhile. The rules are in
// docs/exchange-rules.md, and TestRefillRules checks them.

const (
	// The refill has its own lifecycle next to the status of the trade:
	//
	//   pending -> spot_buy_pending -> spot_bought
	//           -> withdrawal_initiated -> awaiting_security_deposit -> restored
	//
	// It returns from spot_buy_pending to pending while BTC is still missing. Every state
	// can stop in needs_review.
	refillPending             = "pending"
	refillSpotBuyPending      = "spot_buy_pending" // one order is open or its result is unknown
	refillSpotBought          = "spot_bought"      // everything is bought
	refillWithdrawalInitiated = "withdrawal_initiated"
	refillAwaitingDeposit     = "awaiting_security_deposit"
	refillRestored            = "restored"
	refillNeedsReview         = "needs_review"

	refillRetryWindow = time.Hour       // from the first purchase that did not buy everything
	saleCheckAfter    = 3 * time.Minute // from the moment the DEX had the BTC
	saleCheckTimeout  = 20 * time.Second
)

var (
	errRefillPending = errors.New("pool refill confirmation pending")
	errRefillReview  = errors.New("pool refill requires review") // trying again cannot help
	errSaleEnded     = errors.New("the DEX ended the trade")
)

// refillAttempt is one purchase order.
type refillAttempt struct {
	Attempt      int                         `json:"attempt"`
	RequestedBTC float64                     `json:"requested_btc"`
	Spot         *cexaccount.SpotOrderResult `json:"spot,omitempty"`
	CreatedAt    time.Time                   `json:"created_at"`
	// NothingBought is why this order provably spent nothing.
	NothingBought string `json:"nothing_bought,omitempty"`
	// SpotBoughtAt and Withdrawal are on the last order, once everything is bought and sent.
	SpotBoughtAt time.Time         `json:"spot_bought_at,omitzero"`
	Withdrawal   *WithdrawalResult `json:"withdrawal,omitempty"`
}

// refillDetails is saved with the trade.
type refillDetails struct {
	// RequestedBTC is the whole amount to buy back. It is fixed before the first order.
	RequestedBTC float64 `json:"requested_btc,omitempty"`
	// LNDAddress is saved too, so that the exchange's list of addresses can change.
	LNDAddress string          `json:"lnd_address"`
	Attempts   []refillAttempt `json:"attempts"`
	// RetryUntil ends the purchase. It is set once an order did not buy everything.
	RetryUntil time.Time `json:"retry_until,omitzero"`
	LastError  string    `json:"last_error,omitempty"`
	// SecurityDepositReturn is written by the release worker.
	SecurityDepositReturn *securityDepositReturnDetails `json:"security_deposit_return,omitempty"`
}

func decodeRefillDetails(raw json.RawMessage) (r refillDetails, err error) {
	if len(raw) > 0 {
		err = json.Unmarshal(raw, &r)
	}
	if r.RequestedBTC == 0 && len(r.Attempts) > 0 {
		r.RequestedBTC = r.Attempts[0].RequestedBTC // Older versions bought everything with one order.
	}
	return r, err
}

// open is the order whose result is not known yet.
func (r *refillDetails) open() *refillAttempt {
	i := slices.IndexFunc(r.Attempts, func(a refillAttempt) bool {
		return a.NothingBought == "" && !terminalSpotFill(a.Spot, a.RequestedBTC)
	})
	if i < 0 {
		return nil
	}
	return &r.Attempts[i]
}

// bought adds up the orders as if they were one. It is nil while nothing is bought.
func (r *refillDetails) bought() *cexaccount.SpotOrderResult {
	var sum *cexaccount.SpotOrderResult
	for _, a := range r.Attempts {
		if a.NothingBought != "" || !terminalSpotFill(a.Spot, a.RequestedBTC) {
			continue
		}
		spot := *a.Spot
		if sum != nil {
			before, part := sum.Execution, spot.Execution
			total := cexaccount.ExecutionDetail{
				FilledBTC:  wholeSats(before.FilledBTC + part.FilledBTC),
				FilledFiat: fillCost(before) + fillCost(part),
				Fees:       append(slices.Clone(before.Fees), part.Fees...), OrderStatus: "filled",
			}
			total.AverageRate = total.FilledFiat / total.FilledBTC
			spot.Execution, spot.RequestedBTC = &total, total.FilledBTC
		}
		sum = &spot
	}
	return sum
}

func (r *refillDetails) missing() float64 {
	if sum := r.bought(); sum != nil {
		return max(0, wholeSats(r.RequestedBTC-sum.Execution.FilledBTC))
	}
	return r.RequestedBTC
}

func (r *refillDetails) withdrawal() *WithdrawalResult {
	if n := len(r.Attempts); n > 0 {
		return r.Attempts[n-1].Withdrawal
	}
	return nil
}

func wholeSats(btc float64) float64 { return math.Round(btc*1e8) / 1e8 }

func fillCost(fill *cexaccount.ExecutionDetail) float64 {
	if fill.FilledFiat != 0 {
		return fill.FilledFiat
	}
	return fill.AverageRate * fill.FilledBTC
}

// SaleCheck asks a DEX why it ended a trade. It returns "" while the trade goes on.
type SaleCheck func(ctx context.Context, tx *db.Transaction) (problem string, err error)

// WithSaleCheck lets a refill ask the DEX before it buys.
func (tf *TradeFlow) WithSaleCheck(check SaleCheck) *TradeFlow {
	tf.saleCheck = check
	return tf
}

// startRefill is called once the DEX has our BTC and that is saved. Nothing it does can
// stop the sale: the refill worker continues from whatever is saved.
func (tf *TradeFlow) startRefill(ctx context.Context, id uint) {
	tx, err := tf.store.GetTransaction(id)
	if err == nil {
		err = tf.advanceRefill(ctx, tx)
	}
	if err != nil {
		slog.Error("tradeflow: pool refill did not start; the refill worker continues it", "transaction_id", id, "err", err)
	}
}

// buyAndSend runs the exchange steps of a refill from wherever they stopped.
func (tf *TradeFlow) buyAndSend(ctx context.Context, tx *db.Transaction, rc *recoveryContext) error {
	s, err := tf.exchangeSteps(tx.ID, rc.order, 0)
	if err != nil {
		return err
	}
	ctx, cancel := exchangeStepsContext(cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding))
	defer cancel()
	if err = s.buyBack(ctx, rc.lndAddr); err == nil {
		_, err = s.transfer(ctx, s.refill.LNDAddress, "")
	}
	var step *stepError
	if err = s.end(err); errors.Is(err, errRefillPending) || errors.As(err, &step) {
		return nil // Saved on the trade, and the operator was told if needed.
	}
	return err
}

// buyBack returns nil once everything is bought. It sends at most one order per call.
func (s *exchangeSteps) buyBack(ctx context.Context, wallet string) (err error) {
	switch r := s.refill; {
	case r.open() != nil:
		_, err = s.findPurchase(ctx, nil)
	case r.RequestedBTC > 0 && r.missing() == 0:
		return nil
	case s.tx.BTCPoolRefillStatus != refillPending:
		return s.incomplete(LegSpot, "no confirmed purchase")
	case !r.RetryUntil.IsZero() && time.Now().After(r.RetryUntil):
		return s.buyLater(errors.New(r.LastError))
	default:
		_, err = s.buyMissing(ctx, wallet)
	}
	switch {
	case errors.Is(err, cexaccount.ErrNothingBought):
		return s.buyLater(err)
	case err != nil:
		return err
	case s.refill.missing() > 0:
		return errRefillPending // The next call buys the rest.
	}
	return nil
}

func (s *exchangeSteps) buyMissing(ctx context.Context, wallet string) (*cexaccount.SpotOrderResult, error) {
	notSent := func(err error) (*cexaccount.SpotOrderResult, error) {
		return nil, fmt.Errorf("%w: %w", cexaccount.ErrSpotNotSubmitted, err)
	}
	svc, ok := s.tf.svc.(hedgelessCEX)
	if !ok {
		return notSent(errors.New("no exchange access is configured"))
	}
	if s.refill.RequestedBTC == 0 {
		total, err := s.tf.refillAmount(ctx, s.tx, s.order)
		if err == nil && (wallet == "" || !positiveFinite(total)) {
			err = fmt.Errorf("%w: the amount or our wallet address is missing", errRefillReview)
		}
		if err != nil {
			return notSent(err)
		}
		if err := s.save(func(*db.Transaction, *db.DexOfferMeta) error {
			s.refill.RequestedBTC, s.refill.LNDAddress = total, wallet
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if err := s.saleRunning(ctx); err != nil {
		return notSent(err)
	}
	total := s.refill.RequestedBTC
	if err := s.tf.checkSpotSize(ctx, s.order, total); err != nil {
		return notSent(err)
	}
	budget, err := spotBudget(s.order, total)
	if err != nil {
		return notSent(fmt.Errorf("%w: %w", errRefillReview, err))
	}
	// All orders together stay within the price limit and budget of the whole trade.
	budget.QuantityBTC, budget.WithdrawBTC = s.refill.missing(), total
	if sum := s.refill.bought(); sum != nil {
		budget.MaxDebitFiat -= fillCost(sum.Execution) + sum.FeeInCurrency(s.order.FiatCurrency)
	}
	return s.buy(ctx, func(ctx context.Context) (*cexaccount.SpotOrderResult, error) {
		return svc.MarketBuyBTCForRefill(ctx, s.requested, pretrade.Params{
			Provider: s.order.Provider, FiatCurrency: s.order.FiatCurrency, RequiredCapital: s.order.RequiredCapital,
			TradeMode: s.order.TradeMode, Dex: s.order.Dex, PaymentMethod: s.order.PaymentMethod,
			QuotedReferencePrice: quotedReferencePrice(s.order), SpotBudget: budget, SpotClientOrderID: s.purchaseID(),
		})
	})
}

// saleRunning asks the DEX before BTC is bought for a trade that may have ended by now.
// Once the buyer paid, the BTC is sold in any case.
func (s *exchangeSteps) saleRunning(ctx context.Context) error {
	if s.tf.saleCheck == nil || s.tx.Status != db.StatusDexPositionTaken || time.Since(s.tx.DexOfferTaken) < saleCheckAfter {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, saleCheckTimeout)
	defer cancel()
	tx := *s.tx
	problem, err := s.tf.saleCheck(ctx, &tx)
	if err != nil {
		return fmt.Errorf("%s does not answer whether the trade still runs: %w", s.order.Dex, err)
	}
	if problem != "" {
		return fmt.Errorf("%w: %s", errSaleEnded, problem)
	}
	return nil
}

// noteAttempt saves an order before it is sent. Nothing else may be open or bought.
func (s *exchangeSteps) noteAttempt(tx *db.Transaction) error {
	r, n := s.refill, 0
	if tx.BTCPoolRefillStatus != refillPending || r.open() != nil || r.missing() <= 0 {
		return errors.New("another purchase of this trade is open or complete")
	}
	if len(r.Attempts) > 0 {
		n = r.Attempts[len(r.Attempts)-1].Attempt
	}
	r.Attempts = append(r.Attempts, refillAttempt{Attempt: n + 1, RequestedBTC: r.missing(), CreatedAt: time.Now().UTC()})
	tx.BTCPoolRefillStatus = refillSpotBuyPending
	return nil
}

// applyRefillPurchase records what the open order bought.
func (s *exchangeSteps) applyRefillPurchase(tx *db.Transaction, meta *db.DexOfferMeta, spot *cexaccount.SpotOrderResult) error {
	r := s.refill
	a := r.open()
	if a == nil {
		return errors.New("no open purchase order is saved")
	}
	a.Spot = spot
	if r.missing() > 0 {
		r.LastError = fmt.Sprintf("the order bought only %.8f of %.8f BTC", spot.Execution.FilledBTC, a.RequestedBTC)
		tx.BTCPoolRefillStatus = refillPending
		r.startWindow()
		return nil
	}
	a.SpotBoughtAt, r.LastError, r.RetryUntil = time.Now().UTC(), "", time.Time{}
	meta.Transfer = &db.TransferLog{}
	tx.BTCPoolRefillStatus = refillSpotBought
	return nil
}

func (r *refillDetails) startWindow() {
	if r.RetryUntil.IsZero() {
		r.RetryUntil = time.Now().UTC().Add(refillRetryWindow)
	}
}

// buyLater keeps the purchase for the next call and tells the operator once. It stops
// when the time is over or when trying again cannot help.
func (s *exchangeSteps) buyLater(cause error) error {
	if err := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
		r := s.refill
		if a := r.open(); a != nil {
			if errors.Is(cause, cexaccount.ErrSpotNotSubmitted) {
				r.Attempts = slices.DeleteFunc(r.Attempts, func(old refillAttempt) bool { return old.Attempt == a.Attempt })
			} else {
				a.NothingBought = cause.Error()
			}
		}
		r.startWindow()
		r.LastError, meta.CheckingSince = explain(cause), nil
		tx.BTCPoolRefillStatus = refillPending
		return nil
	}); err != nil {
		return err
	}
	r, provider := s.refill, s.order.Provider
	result, left, todo := "No BTC was bought back on "+provider, "", "Buy the BTC yourself and send it to your wallet"
	if sum := r.bought(); sum != nil {
		result = fmt.Sprintf("Only %.8f of %.8f BTC was bought back on %s", sum.Execution.FilledBTC, r.RequestedBTC, provider)
		left = ". It is still on " + provider
		todo = fmt.Sprintf("Buy the missing %.8f BTC yourself and send everything to your wallet", r.missing())
	}
	e := &stepError{leg: LegSpot, venue: provider, cause: cause}
	switch {
	case errors.Is(cause, errSaleEnded):
		e.stopped, e.title = true, "Your turn: BTC purchase stopped"
		e.detail = fmt.Sprintf("%s (%s)%s. Nothing more is bought. Check on the DEX whether your BTC comes back. Buy back only what does not", result, r.LastError, left)
	case errors.Is(cause, errRefillReview), errors.Is(cause, cex.ErrBelowMinimum), time.Now().After(r.RetryUntil):
		e.stopped, e.title = true, "Your turn: BTC was not bought back"
		e.detail = fmt.Sprintf("%s (%s)%s. %s, or retry the refill in the Transactions panel. New trades stay blocked until then", result, r.LastError, left, todo)
	default:
		e.title = "Checking automatically: BTC is not bought back yet"
		e.detail = fmt.Sprintf("%s (%s)%s. The program keeps trying until %s UTC. Don't buy it yourself before then", result, r.LastError, left, r.RetryUntil.Format("15:04"))
		s.tf.notifyNeedsReview(s.id, provider, s.alertKey("retrying"), e.title, e.detail)
	}
	return e
}

// refillAmount is what the DEX got, without collateral that it returns, plus every fee
// on the way. It comes from the saved receipts and never from a wallet balance.
func (tf *TradeFlow) refillAmount(ctx context.Context, tx *db.Transaction, order Order) (float64, error) {
	review := func(reason string) (float64, error) { return 0, fmt.Errorf("%w: %s", errRefillReview, reason) }
	if !db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) {
		return review("the payment to the DEX is not saved")
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return review("the saved trade is not readable")
	}
	switch {
	case tx.Dex == db.DexBisq2:
		return review("unsupported hedgeless Bisq Easy transaction")
	case tx.Dex == db.DexBisq && (meta.BisqExecution == nil || meta.BisqExecution.Stage != db.BisqStageTaken):
		// This payment only reached our own Bisq wallet.
		return review("the Bisq offer is not confirmed as taken")
	case db.IsDurableRoboSats(tx):
		if tf.robo == nil {
			return 0, errors.New("the RoboSats receipt is unavailable")
		}
		session, err := tf.robo.Progress(ctx, uint64(tx.ID))
		if err != nil {
			return 0, err
		}
		if session == nil || !session.Funded || session.Payments["escrow"] == nil {
			return 0, errors.New("the RoboSats escrow is not confirmed")
		}
		// The bond comes back after the sale, so it is never bought.
		escrow, bondFee, escrowFee := session.Payments["escrow"].AmountSat, session.Request.BondFeeSat, session.Request.EscrowFeeSat
		limit := dexaccount.BTCToSats(math.Max(order.BTCAmount, order.RequiredBTCLiquidity-math.Max(0, order.SecurityDepositBTC)))
		if escrow <= 0 || escrow > limit || bondFee < 0 || escrowFee < 0 || bondFee+escrowFee < 0 || bondFee+escrowFee > order.RoutingFeeAllowanceSat {
			return review("the RoboSats escrow or its fees are above what was approved")
		}
		return tf.normalizedRoboRefill(ctx, order, escrow, bondFee+escrowFee, order.SwapOverheadSat)
	case tx.Dex != db.DexBisq && order.ResolvedRoute != nil && order.ResolvedRoute.Settlement == "onchain_hub":
		var receipt db.CexToDexRelayDetails
		if err := json.Unmarshal(tx.CexToDexWithdrawalTxDetails, &receipt); err != nil {
			return review("the payment to the DEX is not readable")
		}
		sent := meta.WalletFunding
		if sent == nil || sent.Address == "" || sent.Address != receipt.DepositAddress || sent.TxID != receipt.TxID ||
			sent.AmountSat != receipt.AmountSat || sent.FeeSat != receipt.FeeSat || order.PlannedSpot == nil ||
			receipt.TxID == "" || receipt.PaymentMethod != "onchain" {
			return review("the payment to the DEX does not match the one our wallet signed")
		}
		return tf.onchainRefill(ctx, order, receipt.AmountSat, receipt.FeeSat)
	}
	return tf.normalizedRefill(ctx, order, order.SwapOverheadSat)
}

// onchainRefill is for a payment whose exact miner fee is known.
func (tf *TradeFlow) onchainRefill(ctx context.Context, o Order, paid, fee int64) (float64, error) {
	deposit := dexaccount.BTCToSats(o.SecurityDepositBTC)
	if fee <= 0 || fee > o.ResolvedRoute.HubFundingFeeSats() || paid <= deposit ||
		paid > dexaccount.BTCToSats(o.RequiredBTCLiquidity) || paid-deposit > dexaccount.BTCToSats(o.BTCAmount) {
		return 0, fmt.Errorf("%w: on-chain receipt outside accepted amount or miner fee budget", errRefillReview)
	}
	amount, err := tf.normalizedPurchase(ctx, o, dexaccount.SatsToBTC(paid-deposit+fee))
	if err != nil {
		return 0, err
	}
	if o.PlannedSpot == nil || !(amount <= o.PlannedSpot.QuantityBTC+0.5e-8) {
		return 0, fmt.Errorf("%w: on-chain refill exceeds approved purchase", errRefillReview)
	}
	return amount, nil
}

// ---- Operator ----

// ErrRefillNotRetryable means the refill does not wait for a purchase, or
// another purchase could spend twice.
var ErrRefillNotRetryable = errors.New("pool refill cannot be retried")

// RetryPoolRefill hands a stopped purchase back to the refill worker with a new time
// limit. It places no order itself. The operator has checked that nobody bought the BTC
// by hand. If the last order is still unknown, the exchange must now confirm what the
// operator saw in its order history.
func (tf *TradeFlow) RetryPoolRefill(ctx context.Context, transactionID uint, operator, note string) (*db.Transaction, error) {
	if tf.store == nil {
		return nil, fmt.Errorf("tradeflow: transaction store is not configured")
	}
	unlock, err := tf.store.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	tx, err := tf.store.GetTransaction(transactionID)
	if err != nil {
		return nil, err
	}
	reject := func(format string, args ...any) (*db.Transaction, error) {
		return nil, fmt.Errorf("%w: "+format, append([]any{ErrRefillNotRetryable}, args...)...)
	}
	if tx.TradeMode != cexaccount.TradeModeHedgelessDoubleCollateral || tx.BTCPoolRefillStatus != refillNeedsReview || tx.TransactionComplete {
		return reject("it is not parked for review")
	}
	if !dexHasBTC(tx.Status) {
		return reject("resolve the trade itself first, its status is %s", tx.Status)
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return nil, err
	}
	s, err := tf.exchangeSteps(tx.ID, rc.order, 0)
	if err != nil {
		return nil, err
	}
	if s.refill.RequestedBTC > 0 && s.refill.missing() == 0 {
		return reject("the BTC was already bought, check its withdrawal to the pool instead")
	}
	status, neverArrived := refillPending, ""
	if a := s.refill.open(); a != nil {
		id, provider := s.purchaseID(), rc.order.Provider
		querier, ok := tf.svc.(spotOrderQuerier)
		if !ok {
			return reject("%s orders cannot be looked up", provider)
		}
		spot, err := querier.QuerySpotOrder(cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding), provider, rc.order.FiatCurrency, "", id)
		switch {
		case cexaccount.SpotOrderMissing(err) && time.Since(a.CreatedAt) < refillRecoveryGrace:
			return reject("order %s is only seconds old and may still appear on %s", id, provider)
		case cexaccount.SpotOrderMissing(err):
			neverArrived = fmt.Sprintf("%s has no order %s, confirmed by %s", provider, id, operator)
		case err != nil:
			return reject("%s can't say what happened to order %s (%v)", provider, id, err)
		case !s.ownsPurchase(spot) || (spot.Unfilled() == nil && !terminalSpotFill(spot, s.requested)):
			return reject("order %s is not finished on %s", id, provider)
		default:
			status = refillSpotBuyPending // The worker looks it up once more and continues.
		}
	}
	if err := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
		meta.ReviewResolutions = append(meta.ReviewResolutions, db.ReviewResolution{
			Action: db.ReviewRetryRefill, Operator: operator, Note: note, At: time.Now().UTC(),
			PreviousStatus: tx.Status, PreviousReason: s.refill.LastError,
		})
		if neverArrived != "" {
			s.refill.open().NothingBought = neverArrived
		}
		s.refill.RetryUntil, s.refill.LastError, meta.CheckingSince = time.Time{}, "", nil
		tx.BTCPoolRefillStatus = status
		return nil
	}); err != nil {
		return nil, err
	}
	tf.rearmAlerts(tx.ID, refillAlerts)
	return tf.store.GetTransaction(tx.ID)
}

// dexHasBTC reports whether the DEX got our BTC and the trade is not parked.
func dexHasBTC(status db.TransactionStatus) bool {
	return status == db.StatusDexPositionTaken || status == db.StatusDexFiatHasArrived || status == db.StatusDexPositionReleased
}

// refillAlerts keeps the alerts of a refill apart from those of its trade.
const refillAlerts = "refill:"

// refillTransferID also finds transfers that older versions sent.
func refillTransferID(id uint, attempt int) string {
	return fmt.Sprintf("pool-refill-%d-%d", id, attempt)
}

// olderRefillTransfer is the transfer that an older version started right after it saved
// the purchase. Whether it was sent is unknown, so it is only looked up.
func olderRefillTransfer(tx *db.Transaction, r *refillDetails) *db.TransferLog {
	if tx.BTCPoolRefillStatus != refillSpotBought || len(r.Attempts) == 0 {
		return nil
	}
	last := r.Attempts[len(r.Attempts)-1]
	at := last.SpotBoughtAt
	if at.IsZero() {
		at = last.CreatedAt
	}
	return &db.TransferLog{Attempts: []db.TransferAttempt{{RequestID: refillTransferID(tx.ID, last.Attempt), At: at}}}
}

func isHedgeless(tx *db.Transaction) bool {
	return strings.EqualFold(tx.TradeMode, cexaccount.TradeModeHedgelessDoubleCollateral)
}
