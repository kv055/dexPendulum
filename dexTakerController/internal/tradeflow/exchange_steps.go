package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"commons/apierror"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/cex"
	"dexTakerController/internal/metrics"
)

// This file is the only code that buys BTC on an exchange for a trade, hedges it and
// sends it out. Every DEX uses it, on the first run and after a restart. A trade without
// a hedge only buys and sends; refill.go has what else is different for it. The rules
// are in docs/exchange-rules.md. TestExchangeRules, TestRefillRules and TestReturnedBTC
// check them.

const (
	exchangeAttempts   = 3                // for a hedge or transfer that provably did nothing
	exchangeLookups    = 4                // per check
	exchangeCheckLimit = 30 * time.Minute // then the trade stops
	transferWindow     = time.Hour        // from the purchase
)

// Tests shorten these.
var (
	exchangeAttemptDelay = 750 * time.Millisecond
	exchangeLookupDelay  = 500 * time.Millisecond
)

// exchangeSteps is one trade between its purchase and its transfer. Every step works
// from the saved trade, so it also continues a trade that was interrupted.
type exchangeSteps struct {
	tf        *TradeFlow
	id        uint // 0 when the trade is not saved, which only tests do
	order     Order
	requested float64 // BTC that the purchase asks for. Without a hedge: the open order, else all of them
	ephemeral string  // replaces id in the IDs of a trade that is not saved
	returned  bool    // hedges BTC that came back from the DEX instead of the purchase

	// The saved trade.
	tx       *db.Transaction
	meta     db.DexOfferMeta
	receipts cexDetailsBundle
	refill   *refillDetails // only for a trade without a hedge
}

func (tf *TradeFlow) exchangeSteps(id uint, order Order, requested float64) (*exchangeSteps, error) {
	s := &exchangeSteps{tf: tf, order: order, requested: requested}
	if tf.store == nil || id == 0 {
		s.ephemeral = ephemeralHedgeBase()
		return s, s.load(&db.Transaction{FiatCurrency: order.FiatCurrency})
	}
	s.id = id
	tx, err := tf.store.GetTransaction(id)
	if err != nil {
		return nil, err
	}
	return s, s.load(tx)
}

func (s *exchangeSteps) load(tx *db.Transaction) error {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	var receipts cexDetailsBundle
	if len(tx.CexTransactionDetails) > 0 {
		if err := json.Unmarshal(tx.CexTransactionDetails, &receipts); err != nil {
			return fmt.Errorf("read exchange receipts: %w", err)
		}
	}
	if isHedgeless(tx) {
		refill, err := decodeRefillDetails(tx.BTCPoolRefillDetails)
		if err != nil {
			return fmt.Errorf("read refill receipts: %w", err)
		}
		s.refill, s.requested = &refill, refill.RequestedBTC
		if order := refill.open(); order != nil {
			s.requested = order.RequestedBTC
		}
		receipts.Spot, receipts.Withdrawal = refill.bought(), refill.withdrawal()
		if meta.Transfer == nil {
			meta.Transfer = olderRefillTransfer(tx, &refill)
		}
	}
	s.tx, s.meta, s.receipts = tx, meta, receipts
	return nil
}

func (s *exchangeSteps) save(change func(*db.Transaction, *db.DexOfferMeta) error) error {
	if s.id != 0 {
		tx, err := s.tf.store.GetTransaction(s.id)
		if err != nil {
			return err
		}
		if err := s.load(tx); err != nil {
			return err
		}
	}
	tx, meta := s.tx, s.meta
	if err := change(tx, &meta); err != nil {
		return err
	}
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	tx.DexOfferCreation = raw
	if s.refill != nil {
		if tx.BTCPoolRefillDetails, err = json.Marshal(s.refill); err != nil {
			return err
		}
	}
	if s.id != 0 {
		if err := s.tf.store.UpdateTransaction(tx); err != nil {
			return err
		}
	}
	return s.load(tx)
}

// note saves what the operator should know about the current step. A trade without a
// hedge keeps it apart from the status of its sale.
func (s *exchangeSteps) note(tx *db.Transaction, text string) {
	if s.refill != nil {
		s.refill.LastError = text
		return
	}
	tx.SetStatus(tx.Status, text)
}

func (s *exchangeSteps) noted() string {
	switch {
	case s.refill != nil:
		return s.refill.LastError
	case s.tx.StatusReason != nil:
		return *s.tx.StatusReason
	}
	return ""
}

// stepError ends an exchange step that did not succeed. Its text is for the operator.
//
// While the program still checks, the trade keeps its status and the worker that owns
// it runs the step again. Once stopped, the trade needs the operator and nothing more
// is sent for it.
type stepError struct {
	stopped bool
	leg     string
	venue   string
	status  db.TransactionStatus // when stopped
	title   string
	detail  string
	cause   error
}

func (e *stepError) Error() string { return e.detail }
func (e *stepError) Unwrap() error { return e.cause }

// Is lets the Bisq executor treat a step that still checks like any other wait.
func (e *stepError) Is(target error) bool { return target == ErrBisqWaiting && !e.stopped }

// NeedsOperator reports whether err stopped a trade for good, with the title of its
// alert.
func NeedsOperator(err error) (title string, stopped bool) {
	var step *stepError
	if !errors.As(err, &step) || !step.stopped {
		return "", false
	}
	return step.title, true
}

func (e *stepError) api() error {
	code := map[string]string{LegSpot: CodeSpotBuyFailed, LegHedge: CodeHedgeFailed, LegWithdrawal: CodeWithdrawalFailed}[e.leg]
	if e.leg == LegHedge && e.status == db.StatusCexTradeflowNeedsReview {
		code = CodeNeedsReconcile // The purchase or hedge exists but does not fit the trade.
	}
	status := http.StatusBadGateway
	if errors.Is(e.cause, context.DeadlineExceeded) || (e.cause != nil && apierror.IsUnreachable(e.cause)) {
		status = http.StatusGatewayTimeout
	}
	return apierror.Wrap(e, code, e.title+". "+e.detail+".").WithStatus(status).WithLeg(e.leg)
}

// checking keeps the trade as it is and tells the operator once. After the limit it
// stops the trade instead. The limit counts from the first check, or from sent if the
// request in question left later.
func (s *exchangeSteps) checking(e stepError, sent time.Time, limitReached string) error {
	first := time.Now().UTC()
	if s.meta.CheckingSince != nil {
		first = *s.meta.CheckingSince
	}
	since := first
	if sent.After(since) {
		since = sent
	}
	if s.id != 0 && time.Since(since) >= exchangeCheckLimit {
		e.stopped, e.title, e.detail = true, "Your turn: "+e.title, limitReached
		return &e
	}
	alert := s.alertKey("checking: " + e.title)
	e.title = "Checking automatically: " + e.title
	if s.id == 0 {
		return &e
	}
	s.tf.notifyNeedsReview(s.id, e.venue, alert, e.title, e.detail)
	if s.meta.CheckingSince == nil || s.noted() != e.detail {
		if err := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
			meta.CheckingSince = &first
			s.note(tx, e.detail)
			return nil
		}); err != nil {
			return fmt.Errorf("%s: save this: %w", e.detail, err)
		}
	}
	return &e
}

// alertKey lets the operator hear about returned BTC or a refill even if another part of
// the same trade already raised the same alert.
func (s *exchangeSteps) alertKey(key string) string {
	switch {
	case s.returned:
		return "returned BTC: " + key
	case s.refill != nil:
		return refillAlerts + key
	}
	return key
}

// incomplete stops a trade whose saved data lacks an earlier step. That never happens
// in normal operation.
func (s *exchangeSteps) incomplete(leg, missing string) error {
	where := s.order.Provider
	if s.refill == nil {
		where += " and " + s.order.HedgeVenue
	}
	return &stepError{stopped: true, leg: leg, venue: s.order.Provider, status: db.StatusCexTradeflowNeedsReview, title: "Your turn: saved trade is incomplete",
		detail: fmt.Sprintf("The saved trade has %s, so nothing more was sent. Compare it with the order history on %s", missing, where)}
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// lookup asks up to four times, until ask reports that it has the answer. Otherwise
// it returns why the result is still unknown. A trade that is already being checked is
// asked about once per pass, so it does not hold up other trades.
func (s *exchangeSteps) lookup(ctx context.Context, ask func() (done bool, unknown error)) (bool, error) {
	times := exchangeLookups
	if s.meta.CheckingSince != nil {
		times = 1
	}
	var unknown error
	for i := range times {
		if i > 0 && pause(ctx, exchangeLookupDelay) != nil {
			break
		}
		var done bool
		if done, unknown = ask(); done {
			return true, unknown
		}
	}
	if unknown == nil {
		unknown = ctx.Err()
	}
	return false, unknown
}

// ---- Buy ----

// buy sends the purchase once. An error that carries cexaccount.ErrNothingBought is proof
// that it bought nothing. That ends a trade with a hedge, because nothing is owed. Without
// a hedge the BTC is already gone, so the caller buys again later.
func (s *exchangeSteps) buy(ctx context.Context, send func(context.Context) (*cexaccount.SpotOrderResult, error)) (*cexaccount.SpotOrderResult, error) {
	if err := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
		if s.refill != nil {
			return s.noteAttempt(tx)
		}
		now := time.Now().UTC()
		meta.PurchaseSentAt = &now
		return nil
	}); err != nil {
		return nil, fmt.Errorf("%w: save the purchase first: %w", cexaccount.ErrSpotNotSubmitted, err)
	}
	start := time.Now()
	spot, err := send(ctx)
	metrics.OrderDuration.WithLabelValues(s.order.Provider, "spot").Observe(time.Since(start).Seconds())
	metrics.OrdersPlaced.WithLabelValues(s.order.Provider, "spot", metrics.Result(err)).Inc()
	if err == nil {
		err = spot.Unfilled()
	} else if errors.Is(err, cex.ErrRefused) {
		err = fmt.Errorf("%w: %w", cexaccount.ErrSpotRefused, err)
	}
	switch {
	case errors.Is(err, cexaccount.ErrNothingBought):
		return nil, err
	case err == nil && terminalSpotFill(spot, s.requested):
		return s.savePurchase(spot)
	case err == nil:
		err = errors.New("the order has no confirmed final fill")
	}
	slog.Warn("exchange steps: purchase result unknown; looking it up", "transaction_id", s.id, "provider", s.order.Provider, "err", err)
	return s.findPurchase(ctx, err)
}

// purchase returns the saved purchase, or looks it up. It never buys.
func (s *exchangeSteps) purchase(ctx context.Context) (*cexaccount.SpotOrderResult, error) {
	if terminalSpotFill(s.receipts.Spot, s.requested) {
		return s.receipts.Spot, nil
	}
	return s.findPurchase(ctx, nil)
}

func (s *exchangeSteps) purchaseID() string {
	if s.refill == nil {
		return spotClientOrderID(s.id)
	}
	if order := s.refill.open(); order != nil {
		return refillSpotClientOrderID(s.id, order.Attempt)
	}
	return ""
}

func (s *exchangeSteps) findPurchase(ctx context.Context, cause error) (*cexaccount.SpotOrderResult, error) {
	orderID := s.purchaseID()
	querier, ok := s.tf.svc.(spotOrderQuerier)
	if s.id != 0 && ok {
		var spot *cexaccount.SpotOrderResult
		found, err := s.lookup(ctx, func() (bool, error) {
			result, err := querier.QuerySpotOrder(ctx, s.order.Provider, s.order.FiatCurrency, "", orderID)
			switch {
			case err != nil:
				return false, err
			case !s.ownsPurchase(result):
				return false, errors.New("the exchange returned no matching order")
			case result.Unfilled() != nil && len(s.meta.HedgeAttempts) == 0:
				return true, result.Unfilled()
			case !terminalSpotFill(result, s.requested):
				return false, fmt.Errorf("the order is %s", spotFillStatus(result))
			}
			spot = result
			return true, nil
		})
		if found && err != nil {
			return nil, err
		}
		if found {
			return s.savePurchase(spot)
		}
		if cause == nil {
			cause = err
		}
	}
	if cause == nil {
		cause = errors.New("the order cannot be looked up")
	}
	provider := s.order.Provider
	next, todo := "hedges whatever was bought", fmt.Sprintf("No hedge was opened. Check the order on %s, sell or hedge any BTC it bought, then close this trade", provider)
	if s.refill != nil {
		next, todo = "continues with whatever was bought", fmt.Sprintf("Check the order on %s, then retry the refill in the Transactions panel. Any BTC it bought is still on %s", provider, provider)
	}
	return nil, s.checking(stepError{leg: LegSpot, venue: provider, status: db.StatusCexTradeflowNeedsReview, cause: cause,
		title: "purchase result unknown",
		detail: fmt.Sprintf("The result of BTC purchase %s on %s is not known yet (%s). Nothing is bought again. The program looks it up for %s and %s",
			orderID, provider, explain(cause), minutes(exchangeCheckLimit), next),
	}, time.Time{}, fmt.Sprintf("The result of BTC purchase %s on %s is still unknown after %s (%s). %s",
		orderID, provider, minutes(exchangeCheckLimit), explain(cause), todo))
}

func minutes(d time.Duration) string { return fmt.Sprintf("%.0f minutes", d.Minutes()) }

// ownsPurchase reports whether a receipt belongs to this trade's order.
func (s *exchangeSteps) ownsPurchase(spot *cexaccount.SpotOrderResult) bool {
	if spot == nil || spot.Execution == nil || !strings.EqualFold(spot.Provider, s.order.Provider) {
		return false
	}
	return !strings.EqualFold(s.order.Provider, "binance") || (spot.ClientOrderID == s.purchaseID() && strings.EqualFold(spot.Side, "buy") &&
		strings.EqualFold(spot.Pair, "BTC"+s.order.FiatCurrency) && sameBTC(spot.RequestedBTC, s.requested))
}

func (s *exchangeSteps) savePurchase(spot *cexaccount.SpotOrderResult) (*cexaccount.SpotOrderResult, error) {
	err := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
		meta.CheckingSince = nil
		s.note(tx, "")
		if s.refill != nil {
			return s.applyRefillPurchase(tx, meta, spot)
		}
		return applyPurchase(tx, meta, spot)
	})
	if err != nil {
		return nil, fmt.Errorf("the purchase on %s went through (order %s), but it could not be saved: %w", s.order.Provider, spot.OrderID, err)
	}
	slog.Info("exchange steps: BTC bought", "transaction_id", s.id, "provider", s.order.Provider, "order_id", spot.OrderID, "filled_btc", spot.Execution.FilledBTC)
	return spot, nil
}

// ---- Hedge ----

// hedge protects the purchase. It returns a hedge only if the trade may continue: the
// purchase is usable and the full hedge is open and saved.
func (s *exchangeSteps) hedge(ctx context.Context) (*cexaccount.HedgeOpenResult, error) {
	spot, saved := s.receipts.Spot, s.receipts.Hedge
	if saved != nil && s.tx.Status == db.StatusCexTradeSuccessful {
		return saved, nil
	}
	if !terminalSpotFill(spot, s.requested) {
		return nil, s.incomplete(LegHedge, "no confirmed purchase")
	}
	bought, venue, hedge := spot.Execution.FilledBTC, s.order.HedgeVenue, saved
	_, unusable := checkSpotFill(spot, s.order, s.requested)
	size, err := s.hedgeSize(ctx, unusable)
	if err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, s.unhedged(unhedgedDetail(unusable.Error(), bought, venue), db.StatusCexTradeflowNeedsReview, unusable)
	}
	if hedge == nil {
		if hedge, err = s.openHedge(ctx, size); err != nil {
			return nil, err
		}
	}
	full := sameBTC(hedge.BTCNotional, size)
	if full && unusable == nil {
		if err := s.saveHedge(hedge, db.StatusCexTradeSuccessful, ""); err != nil {
			return nil, fmt.Errorf("the hedge on %s is open (order %s), but it could not be saved: %w", venue, hedge.OrderID, err)
		}
		slog.Info("exchange steps: hedge open", "transaction_id", s.id, "venue", venue, "order_id", hedge.OrderID, "size_btc", hedge.BTCNotional)
		return hedge, nil
	}
	cause := unusable
	if cause == nil {
		cause = fmt.Errorf("the hedge order filled only %.8f of %.8f BTC", hedge.BTCNotional, size)
	}
	detail := reviewHedgedDetail(cause.Error(), bought, hedge.BTCNotional, venue)
	if saved == nil {
		if err := s.saveHedge(hedge, s.tx.Status, detail); err != nil {
			return nil, err
		}
	}
	return nil, &stepError{stopped: true, leg: LegHedge, venue: venue, status: db.StatusCexTradeflowNeedsReview, cause: cause,
		title: "Your turn: trade stopped after the hedge", detail: detail}
}

// hedgeOrders is the list of hedge orders that the current step adds to.
func (s *exchangeSteps) hedgeOrders(meta *db.DexOfferMeta) *[]db.HedgeAttemptMeta {
	if s.returned {
		return &meta.RefundHedge.Attempts
	}
	return &meta.HedgeAttempts
}

// exposure is the BTC that needs the hedge, for the operator.
func (s *exchangeSteps) exposure() string {
	if s.returned {
		return fmt.Sprintf("%.8f BTC came back from the DEX", s.meta.RefundHedge.SizeBTC)
	}
	return fmt.Sprintf("%.8f BTC was bought on %s", s.receipts.Spot.Execution.FilledBTC, s.order.Provider)
}

func (s *exchangeSteps) unhedged(detail string, status db.TransactionStatus, cause error) error {
	metrics.HedgeFailures.WithLabelValues(s.order.HedgeVenue).Inc()
	return &stepError{stopped: true, leg: LegHedge, venue: s.order.HedgeVenue, status: status, title: "Your turn: BTC is not hedged", detail: detail, cause: cause}
}

// hedgeUnsent keeps trying a hedge that did not leave yet.
func (s *exchangeSteps) hedgeUnsent(cause error) error {
	venue := s.order.HedgeVenue
	return s.checking(stepError{leg: LegHedge, venue: venue, status: db.StatusHedgeFailedNeedsReview, cause: cause,
		title:  "BTC is not hedged yet",
		detail: fmt.Sprintf("UNHEDGED: %s, but the hedge on %s could not be sent yet (%s). The program keeps trying for %s", s.exposure(), venue, explain(cause), minutes(exchangeCheckLimit)),
	}, time.Time{}, fmt.Sprintf("UNHEDGED: %s, but the hedge on %s could not be sent for %s (%s). Sell or hedge the BTC, then close this trade", s.exposure(), venue, minutes(exchangeCheckLimit), explain(cause)))
}

// hedgeSize is the planned hedge, or for an incomplete purchase what was bought,
// rounded down to the exchange's step. Zero means it is below the smallest order.
func (s *exchangeSteps) hedgeSize(ctx context.Context, unusable error) (float64, error) {
	for _, a := range s.meta.HedgeAttempts {
		if a.SizeBTC > 0 {
			return a.SizeBTC, nil
		}
	}
	if unusable == nil || spotMatchesOrder(s.receipts.Spot, s.requested) {
		return s.order.HedgeNotionalBTC, nil
	}
	instrument := s.tf.resolveHedgeInstrument(ctx, s.order.HedgeVenue, s.order.HedgeInstrument)
	limit := math.Min(s.order.HedgeNotionalBTC, s.receipts.Spot.Execution.FilledBTC)
	var size float64
	if ok, err := s.lookup(ctx, func() (_ bool, err error) {
		size, err = s.tf.svc.HedgeSizeWithin(ctx, s.order.HedgeVenue, instrument, limit)
		return err == nil, err
	}); !ok {
		return 0, s.hedgeUnsent(err)
	}
	return size, nil
}

// openHedge returns the order that is really open, which can be smaller than size. It
// sends a new order only while every earlier one is proven empty.
func (s *exchangeSteps) openHedge(ctx context.Context, size float64) (*cexaccount.HedgeOpenResult, error) {
	var refusal error
	for {
		for _, a := range *s.hedgeOrders(&s.meta) {
			if a.Empty {
				continue
			}
			hedge, err := s.settleHedge(ctx, a, size)
			if hedge != nil || err != nil {
				return hedge, err
			}
			refusal = fmt.Errorf("order %s was closed without a fill", a.ClientOrderID)
		}
		n := len(*s.hedgeOrders(&s.meta))
		if n >= exchangeAttempts {
			if refusal == nil {
				refusal = errors.New("every order was refused or closed without a fill")
			}
			return nil, s.unhedged(fmt.Sprintf("UNHEDGED: %s, but %s opened no hedge in %d attempts (%s). Sell or hedge the BTC, then close this trade",
				s.exposure(), s.order.HedgeVenue, n, explain(refusal)), db.StatusHedgeFailedNeedsReview, refusal)
		}
		if n > 0 {
			if err := pause(ctx, exchangeAttemptDelay); err != nil {
				return nil, s.hedgeUnsent(err)
			}
		}
		refused, err := s.sendHedge(ctx, n+1, size)
		if err != nil {
			return nil, err
		}
		refusal = refused
	}
}

// sendHedge sends one new hedge order. It returns why the exchange refused it, if it
// did. For every other result the order is looked up next.
func (s *exchangeSteps) sendHedge(ctx context.Context, attempt int, size float64) (refused, _ error) {
	venue := s.order.HedgeVenue
	instrument := s.tf.resolveHedgeInstrument(ctx, venue, s.order.HedgeInstrument)
	var account *db.HedgeAccountIdentity
	var position *cexaccount.HedgeSnapshot
	if ok, err := s.lookup(ctx, func() (_ bool, err error) {
		if account, err = s.tf.resolveHedgeAccount(ctx, venue, s.order.HedgeAccount); err != nil {
			return false, err
		}
		position, err = s.tf.liveHedgePosition(ctx, venue, instrument, account)
		if err == nil && position == nil {
			err = errors.New("the exchange returned no position")
		}
		return err == nil, err
	}); !ok {
		return nil, s.hedgeUnsent(fmt.Errorf("check the futures account: %w", err))
	}
	if position.Side != "flat" || position.SizeBTC != 0 {
		return nil, s.unhedged(fmt.Sprintf("UNHEDGED: %s. The futures account on %s already holds a %s position of %.8f BTC, so no hedge was sent. Check that position, then sell or hedge the BTC and close this trade",
			s.exposure(), venue, position.Side, position.SizeBTC), db.StatusHedgeFailedNeedsReview, nil)
	}

	a := db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: s.hedgeID(attempt), Venue: venue, Instrument: instrument, Account: account, SizeBTC: size, At: time.Now().UTC().Format(time.RFC3339)}
	if err := s.noteHedge(a); err != nil {
		return nil, s.hedgeUnsent(fmt.Errorf("save the hedge order first: %w", err))
	}
	start := time.Now()
	reply, err := s.tf.openHedgeOrder(ctx, venue, instrument, s.order.HedgeSide, size, s.order.Leverage, a.ClientOrderID, account)
	metrics.OrderDuration.WithLabelValues(venue, "hedge").Observe(time.Since(start).Seconds())
	metrics.OrdersPlaced.WithLabelValues(venue, "hedge", metrics.Result(err)).Inc()
	switch {
	case errors.Is(err, cex.ErrNotSent):
		if saveErr := s.save(func(_ *db.Transaction, meta *db.DexOfferMeta) error {
			orders := s.hedgeOrders(meta)
			*orders = slices.DeleteFunc(*orders, func(old db.HedgeAttemptMeta) bool { return old.ClientOrderID == a.ClientOrderID })
			return nil
		}); saveErr != nil {
			return nil, saveErr
		}
		return nil, s.hedgeUnsent(err)
	case errors.Is(err, cex.ErrRefused):
		slog.Warn("exchange steps: hedge refused", "transaction_id", s.id, "venue", venue, "client_order_id", a.ClientOrderID, "err", err)
		a.Empty = true
		return err, s.noteHedge(a)
	case err != nil:
		slog.Warn("exchange steps: hedge result unknown; looking it up", "transaction_id", s.id, "venue", venue, "client_order_id", a.ClientOrderID, "err", err)
		return nil, nil
	case reply != nil && strings.TrimSpace(reply.OrderID) != "":
		a.OrderID = strings.TrimSpace(reply.OrderID)
		if reply.Instrument != "" {
			a.Instrument = reply.Instrument
		}
		if reply.Account.IsPinned() {
			a.Account = reply.Account
		}
		if err := s.noteHedge(a); err != nil {
			// The saved client ID is enough to find the order.
			slog.Warn("exchange steps: cannot save the hedge order ID", "transaction_id", s.id, "order_id", a.OrderID, "err", err)
		}
	}
	return nil, nil
}

func (s *exchangeSteps) hedgeID(attempt int) string {
	if s.id == 0 {
		return fmt.Sprintf("%s-%d", s.ephemeral, attempt)
	}
	if s.returned {
		return clientOrderID(s.id, "r", attempt)
	}
	return hedgeClientOrderID(s.id, attempt)
}

func (s *exchangeSteps) noteHedge(a db.HedgeAttemptMeta) error {
	return s.save(func(_ *db.Transaction, meta *db.DexOfferMeta) error {
		same := func(old db.HedgeAttemptMeta) bool { return old.ClientOrderID == a.ClientOrderID }
		orders := s.hedgeOrders(meta)
		if i := slices.IndexFunc(*orders, same); i >= 0 {
			(*orders)[i] = a
		} else {
			*orders = append(*orders, a)
		}
		return nil
	})
}

// settleHedge finds out what became of one sent order. It returns the open hedge, or
// neither a hedge nor an error once the order is proven empty and that is saved.
func (s *exchangeSteps) settleHedge(ctx context.Context, a db.HedgeAttemptMeta, size float64) (*cexaccount.HedgeOpenResult, error) {
	side, venue := strings.ToLower(strings.TrimSpace(s.order.HedgeSide)), s.order.HedgeVenue
	if a.Instrument == "" {
		a.Instrument = s.order.HedgeInstrument
	}
	if !a.Account.IsPinned() {
		a.Account = s.order.HedgeAccount
	}
	var hedge *cexaccount.HedgeOpenResult
	settled, unknown := s.lookup(ctx, func() (bool, error) {
		order, err := s.tf.queryHedgeOrder(ctx, venue, a.Instrument, a.OrderID, a.ClientOrderID, a.Account)
		switch {
		case err != nil:
			return false, err
		case order == nil:
			return false, errors.New("the exchange returned no order")
		case order.Side != "" && !strings.EqualFold(order.Side, side):
			return false, fmt.Errorf("the order is %s instead of %s", order.Side, side)
		case !hedgeOrderClosed(order.Status):
			return false, fmt.Errorf("the order is %q with %.8f BTC filled", order.Status, order.FilledBTC)
		case order.FilledBTC == 0 && !strings.EqualFold(order.Status, "filled"):
			return true, nil
		case !(order.FilledBTC > 0 && order.FilledBTC < size+0.5e-8):
			return false, fmt.Errorf("the order reports a fill of %.8f of %.8f BTC", order.FilledBTC, size)
		}
		instrument := order.Instrument
		if instrument == "" {
			instrument = a.Instrument
		}
		position, err := s.tf.liveHedgePosition(ctx, venue, instrument, a.Account)
		if err != nil {
			return false, fmt.Errorf("the order filled %.8f BTC, but the position is not readable: %w", order.FilledBTC, err)
		}
		if position == nil || position.Side != side || !sameBTC(position.SizeBTC, order.FilledBTC) {
			return false, fmt.Errorf("the order filled %.8f BTC, but the position does not match", order.FilledBTC)
		}
		account := a.Account
		if !account.IsPinned() {
			account = position.Account
		}
		hedge = &cexaccount.HedgeOpenResult{Venue: venue, Instrument: instrument, Side: side, BTCNotional: order.FilledBTC, OrderID: order.OrderID,
			ClientOrderID: a.ClientOrderID, Account: account, Status: order.Status, SubmittedAt: a.At}
		if hedge.OrderID == "" {
			hedge.OrderID = a.OrderID
		}
		return true, nil
	})
	if hedge != nil {
		return hedge, nil
	}
	if settled {
		a.Empty = true
		return nil, s.noteHedge(a)
	}
	sent, _ := time.Parse(time.RFC3339, a.At)
	return nil, s.checking(stepError{leg: LegHedge, venue: venue, status: db.StatusHedgeFailedNeedsReview, cause: unknown,
		title: "hedge result unknown",
		detail: fmt.Sprintf("%s. The result of hedge order %s on %s is not known yet (%s), so the BTC may be unhedged. No second hedge is sent. The program looks the order up for %s",
			s.exposure(), a.ClientOrderID, venue, explain(unknown), minutes(exchangeCheckLimit)),
	}, sent, fmt.Sprintf("%s. The result of hedge order %s on %s is still unknown after %s (%s), so the BTC may be unhedged. Check that order and the futures position, then sell the BTC and close any short together",
		s.exposure(), a.ClientOrderID, venue, minutes(exchangeCheckLimit), explain(unknown)))
}

// hedgeOrderClosed reports whether an order can no longer fill.
func hedgeOrderClosed(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "filled", "cancelled", "canceled", "rejected", "expired", "expired_in_match":
		return true
	}
	return false
}

func (s *exchangeSteps) saveHedge(hedge *cexaccount.HedgeOpenResult, status db.TransactionStatus, reason string) error {
	return s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
		meta.CheckingSince = nil
		return applyHedge(tx, meta, s.order, s.receipts.Spot, hedge, status, reason)
	})
}

// ---- Transfer ----

// transfer sends the BTC to target, or finds the transfer that was already sent.
func (s *exchangeSteps) transfer(ctx context.Context, target, settlement string) (*WithdrawalResult, error) {
	spot, provider := s.receipts.Spot, s.order.Provider
	if s.receipts.Withdrawal != nil {
		return s.receipts.Withdrawal, nil
	}
	ready := s.receipts.Hedge != nil && s.tx.Status == db.StatusCexTradeSuccessful
	if s.refill != nil {
		ready = s.tx.BTCPoolRefillStatus == refillSpotBought
	}
	if spot == nil || !ready || strings.TrimSpace(target) == "" {
		return nil, s.incomplete(LegWithdrawal, "no confirmed purchase, no confirmed hedge or no destination")
	}
	amount, err := checkSpotFill(spot, s.order, s.requested)
	if err != nil {
		return nil, s.transferStopped(amount, err.Error(), err)
	}
	if s.meta.Transfer == nil {
		return nil, s.transferStopped(amount, "This trade was saved by an older version, so it is not known whether the BTC was already sent", nil)
	}
	var refusal error
	for {
		n := len(s.meta.Transfer.Attempts)
		if n > 0 && !s.meta.Transfer.Attempts[n-1].Refused {
			return s.findTransfer(ctx, s.meta.Transfer.Attempts[n-1], amount, target, settlement)
		}
		if n >= exchangeAttempts {
			if refusal == nil {
				refusal = errors.New("every transfer was refused")
			}
			return nil, s.transferStopped(amount, fmt.Sprintf("%s refused the transfer %d times (%s)", provider, n, explain(refusal)), refusal)
		}
		if deadline := s.transferDeadline(); !deadline.IsZero() && time.Now().After(deadline) {
			return nil, s.transferStopped(amount, fmt.Sprintf("The transfer was not sent before its time limit at %s UTC", deadline.UTC().Format("15:04")), refusal)
		}
		if n > 0 {
			if err := pause(ctx, exchangeAttemptDelay); err != nil {
				return nil, s.transferUnsent(amount, err)
			}
		}
		a := db.TransferAttempt{RequestID: s.transferID(n + 1), At: time.Now().UTC()}
		if err := s.noteTransfer(a); err != nil {
			return nil, s.transferUnsent(amount, fmt.Errorf("save the transfer first: %w", err))
		}
		start := time.Now()
		reply, err := s.tf.svc.WithdrawSpotToLND(ctx, provider, amount, target, a.RequestID)
		metrics.OrderDuration.WithLabelValues(provider, "withdrawal").Observe(time.Since(start).Seconds())
		metrics.OrdersPlaced.WithLabelValues(provider, "withdrawal", metrics.Result(err)).Inc()
		switch {
		case errors.Is(err, cex.ErrNotSent):
			if saveErr := s.save(func(_ *db.Transaction, meta *db.DexOfferMeta) error {
				meta.Transfer.Attempts = slices.DeleteFunc(meta.Transfer.Attempts, func(old db.TransferAttempt) bool { return old.RequestID == a.RequestID })
				return nil
			}); saveErr != nil {
				return nil, saveErr
			}
			return nil, s.transferUnsent(amount, err)
		case errors.Is(err, cex.ErrRefused):
			slog.Warn("exchange steps: transfer refused", "transaction_id", s.id, "provider", provider, "request_id", a.RequestID, "err", err)
			refusal, a.Refused = err, true
			if err := s.noteTransfer(a); err != nil {
				return nil, err
			}
		case err == nil && reply != nil && strings.TrimSpace(reply.WithdrawalID) != "":
			result := &WithdrawalResult{Provider: provider, WithdrawalID: reply.WithdrawalID, ClientRequestID: reply.ClientRequestID, WalletAddress: reply.WalletAddress, AmountBTC: amount, CexStatus: "submitted"}
			if result.ClientRequestID == "" {
				result.ClientRequestID = a.RequestID
			}
			return result, s.saveTransfer(result, target, settlement)
		default:
			slog.Warn("exchange steps: transfer result unknown; looking it up", "transaction_id", s.id, "provider", provider, "request_id", a.RequestID, "err", err)
		}
	}
}

func (s *exchangeSteps) findTransfer(ctx context.Context, a db.TransferAttempt, amount float64, target, settlement string) (*WithdrawalResult, error) {
	provider := s.order.Provider
	var sent *cexaccount.WithdrawalStatus
	_, unknown := s.lookup(ctx, func() (bool, error) {
		status, err := s.tf.svc.WithdrawalAlreadySent(ctx, provider, a.RequestID, amount, target, withdrawalLookback)
		if err != nil {
			return false, err
		}
		if status == nil || strings.TrimSpace(status.WithdrawalID) == "" {
			return false, errors.New("the exchange lists no such transfer")
		}
		sent = status
		return true, nil
	})
	if sent != nil {
		result := &WithdrawalResult{Provider: provider, WithdrawalID: sent.WithdrawalID, ClientRequestID: a.RequestID, WalletAddress: strings.TrimSpace(sent.Address), AmountBTC: amount, CexStatus: sent.CexStatus}
		if result.WalletAddress == "" {
			result.WalletAddress = target
		}
		return result, s.saveTransfer(result, target, settlement)
	}
	meanwhile := " The hedge stays open."
	if s.refill != nil {
		meanwhile = ""
	}
	return nil, s.checking(stepError{leg: LegWithdrawal, venue: provider, status: db.StatusCexTradeflowNeedsReview, cause: unknown,
		title: "transfer result unknown",
		detail: fmt.Sprintf("The result of transfer %s of %.8f BTC from %s is not known yet (%s). It is not sent again.%s The program looks the transfer up for %s",
			a.RequestID, amount, provider, explain(unknown), meanwhile, minutes(exchangeCheckLimit)),
	}, a.At, fmt.Sprintf("The result of transfer %s of %.8f BTC from %s is still unknown after %s (%s).%s Check the withdrawal history on %s. If nothing was sent, %s",
		a.RequestID, amount, provider, minutes(exchangeCheckLimit), explain(unknown), s.openHedgeNote(), provider, s.leftoverAdvice()))
}

// openHedgeNote reminds the operator of the hedge, if the trade has one.
func (s *exchangeSteps) openHedgeNote() string {
	if s.receipts.Hedge == nil {
		return ""
	}
	return fmt.Sprintf(" The hedge of %.8f BTC on %s is still open.", s.receipts.Hedge.BTCNotional, s.order.HedgeVenue)
}

// leftoverAdvice is what the operator does with BTC that stays on the exchange.
func (s *exchangeSteps) leftoverAdvice() string {
	if s.refill != nil {
		return "send the BTC to your wallet yourself. New trades stay blocked until then"
	}
	return "sell the BTC and close the short together, then close this trade"
}

// transferDeadline is zero if there is none, because the BTC goes to our own wallet.
func (s *exchangeSteps) transferDeadline() time.Time {
	if s.refill != nil {
		return time.Time{}
	}
	deadline := s.tx.CexTransactionTimestamp.Add(transferWindow)
	if plan := s.order.BisqPlan; plan != nil && !plan.DeadlineAt.IsZero() && plan.DeadlineAt.Before(deadline) {
		return plan.DeadlineAt
	}
	return deadline
}

func (s *exchangeSteps) transferID(attempt int) string {
	if s.refill != nil {
		return refillTransferID(s.id, attempt)
	}
	id := fmt.Sprintf("tradeflow-%d", s.id)
	if s.id == 0 {
		id = "tradeflow-" + s.ephemeral
	}
	if attempt > 1 {
		id = fmt.Sprintf("%s-%d", id, attempt)
	}
	return id
}

func (s *exchangeSteps) noteTransfer(a db.TransferAttempt) error {
	return s.save(func(_ *db.Transaction, meta *db.DexOfferMeta) error {
		same := func(old db.TransferAttempt) bool { return old.RequestID == a.RequestID }
		if i := slices.IndexFunc(meta.Transfer.Attempts, same); i >= 0 {
			meta.Transfer.Attempts[i] = a
		} else {
			meta.Transfer.Attempts = append(meta.Transfer.Attempts, a)
		}
		return nil
	})
}

func (s *exchangeSteps) transferUnsent(amount float64, cause error) error {
	provider, done := s.order.Provider, "bought and hedged"
	if s.refill != nil {
		done = "bought"
	}
	return s.checking(stepError{leg: LegWithdrawal, venue: provider, status: db.StatusCexTradeflowNeedsReview, cause: cause,
		title:  "BTC not sent yet",
		detail: fmt.Sprintf("%.8f BTC is %s, but the transfer from %s could not be sent yet (%s). The program keeps trying for %s", amount, done, provider, explain(cause), minutes(exchangeCheckLimit)),
	}, time.Time{}, s.leftOnExchange(amount, fmt.Sprintf("The transfer from %s could not be sent for %s (%s)", provider, minutes(exchangeCheckLimit), explain(cause))))
}

func (s *exchangeSteps) transferStopped(amount float64, reason string, cause error) error {
	return &stepError{stopped: true, leg: LegWithdrawal, venue: s.order.Provider, status: db.StatusCexTradeflowNeedsReview, cause: cause,
		title: "Your turn: BTC was not sent", detail: s.leftOnExchange(amount, reason)}
}

func (s *exchangeSteps) leftOnExchange(amount float64, reason string) string {
	if s.meta.Transfer == nil {
		return fmt.Sprintf("%s. Check the withdrawal history on %s.%s", reason, s.order.Provider, s.openHedgeNote())
	}
	advice := s.leftoverAdvice()
	return fmt.Sprintf("%s. The BTC (%.8f) is still on %s.%s %s", reason, amount, s.order.Provider, s.openHedgeNote(), strings.ToUpper(advice[:1])+advice[1:])
}

func (s *exchangeSteps) saveTransfer(result *WithdrawalResult, target, settlement string) error {
	err := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
		meta.CheckingSince = nil
		if s.refill != nil {
			s.refill.Attempts[len(s.refill.Attempts)-1].Withdrawal, s.refill.LastError = result, ""
			tx.BTCPoolRefillStatus = refillWithdrawalInitiated
			return nil
		}
		return applyTransfer(tx, meta, s.order, s.receipts, result, target, settlement)
	})
	if err != nil {
		return fmt.Errorf("the transfer from %s was sent (ID %s), but it could not be saved: %w", s.order.Provider, result.WithdrawalID, err)
	}
	slog.Info("exchange steps: BTC sent", "transaction_id", s.id, "provider", s.order.Provider, "withdrawal_id", result.WithdrawalID, "amount_btc", result.AmountBTC)
	return nil
}

// ---- BTC that came back from the DEX ----

// HedgeReturnedBTC opens one new hedge for BTC that came back after its hedge was
// closed, with the same rules as the first hedge. proof is why the BTC counts as back.
//
// The trade stops for the operator before anything is sent, so no other worker goes on
// with the sale. Call this again until the saved RefundHedge is done.
func (tf *TradeFlow) HedgeReturnedBTC(ctx context.Context, tx *db.Transaction, proof string) error {
	if tf.store == nil {
		return errors.New("tradeflow: a new hedge requires a transaction store")
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return err
	}
	s, err := tf.exchangeSteps(tx.ID, rc.order, rc.requestedSpotBTC())
	if err != nil {
		return err
	}
	first := s.receipts.Hedge
	switch {
	case first == nil || !(first.BTCNotional > 0):
		return errors.New("tradeflow: the first hedge of this trade is not saved")
	case s.meta.RefundHedge == nil:
		if err := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
			meta.RefundHedge = &db.RefundHedge{Proof: proof, SizeBTC: first.BTCNotional, StartedAt: time.Now().UTC()}
			meta.CheckingSince = nil
			tx.SetStatus(db.StatusTransactionNeedsReview, "The BTC came back from the DEX. A new hedge is being opened")
			return nil
		}); err != nil {
			return err
		}
	case s.meta.RefundHedge.Done:
		return nil
	}
	s.returned = true
	s.order.HedgeVenue, s.order.HedgeInstrument, s.order.HedgeSide, s.order.HedgeAccount = first.Venue, first.Instrument, first.Side, first.Account
	ctx, cancel := exchangeStepsContext(ctx)
	defer cancel()

	size, venue, opened := s.meta.RefundHedge.SizeBTC, first.Venue, 0.0
	hedge, err := s.openHedge(ctx, size)
	var step *stepError
	switch {
	case err == nil:
		opened = hedge.BTCNotional
		step = &stepError{stopped: true, leg: LegHedge, venue: venue, title: "Your turn: BTC came back and is hedged again",
			detail: fmt.Sprintf("%s. The new hedge of %.8f BTC on %s is open. Sell the BTC and close the short together, then close this trade", s.exposure(), opened, venue)}
		if !sameBTC(opened, size) {
			step.title = "Your turn: BTC came back and is only partly hedged"
			step.detail = fmt.Sprintf("UNHEDGED: %s, but the new hedge on %s filled only %.8f of %.8f BTC. Sell the BTC and close the short together, then close this trade", s.exposure(), venue, opened, size)
		}
	case !errors.As(err, &step):
		return err
	case !step.stopped:
		return nil // Saved on the trade, and the operator was told.
	}
	step.status = db.StatusTransactionNeedsReview
	if err := s.end(step, func(meta *db.DexOfferMeta) { meta.RefundHedge.Done, meta.RefundHedge.OpenBTC = true, opened }); !errors.Is(err, step) {
		return err
	}
	return nil
}

// ---- Trades that run all steps in one go ----

// finish hedges and sends a saved purchase. If the trade must stop, it is saved for
// review and the operator is told.
func (s *exchangeSteps) finish(ctx context.Context, target, settlement string) (*Result, error) {
	hedge, err := s.hedge(ctx)
	if err != nil {
		return nil, s.end(err)
	}
	withdrawal, err := s.transfer(ctx, target, settlement)
	if err != nil {
		return nil, s.end(err)
	}
	return &Result{SpotBuy: s.receipts.Spot, Hedge: hedge, TradeMode: cexaccount.TradeModeHedgefullSingleCollateral, Withdrawal: withdrawal, TransactionID: s.id}, nil
}

// end saves a stopped trade for review, with anything else that must be saved at the
// same time. Without a hedge only the refill stops, and the sale goes on. The operator is
// told first, so a restart in between can repeat the alert but never lose it.
func (s *exchangeSteps) end(err error, also ...func(*db.DexOfferMeta)) error {
	var step *stepError
	if !errors.As(err, &step) || !step.stopped || s.id == 0 {
		return err
	}
	slog.Error("exchange steps: trade needs review", "transaction_id", s.id, "leg", step.leg, "err", step.detail)
	key := string(step.status)
	if s.refill != nil {
		key = refillNeedsReview
	}
	s.tf.notifyNeedsReview(s.id, step.venue, s.alertKey(key), step.title, step.detail)
	if saveErr := s.save(func(tx *db.Transaction, meta *db.DexOfferMeta) error {
		meta.CheckingSince = nil
		for _, change := range also {
			change(meta)
		}
		if s.refill != nil {
			s.refill.LastError, tx.BTCPoolRefillStatus = step.detail, refillNeedsReview
			return nil
		}
		tx.SetStatus(step.status, step.detail)
		return nil
	}); saveErr != nil {
		return fmt.Errorf("%s: save this: %w", step.detail, saveErr)
	}
	return err
}

// apiError words a failed step for the dashboard.
func (s *exchangeSteps) apiError(err error) error {
	var step *stepError
	if errors.As(err, &step) {
		return step.api()
	}
	if errors.Is(err, cexaccount.ErrNothingBought) {
		return spotBuyFailed(s.order.Provider, err, err)
	}
	return apierror.Wrapf(err, CodeBookkeepingFailed, "The trade could not be saved: %s. The program continues it from the last saved step. Don't start it again; check the Postgres container.", explain(err)).
		WithStatus(http.StatusInternalServerError)
}

// resumeExchangeSteps continues a trade that was interrupted, or whose last result was
// unknown. An error that carries cexaccount.ErrNothingBought ends the trade.
func (tf *TradeFlow) resumeExchangeSteps(ctx context.Context, tx *db.Transaction) (err error) {
	defer func() { metrics.TradeflowRecoveries.WithLabelValues("exchange", metrics.Result(err)).Inc() }()
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return err
	}
	settlement, err := settlementFor(rc.order)
	if err != nil {
		return err
	}
	s, err := tf.exchangeSteps(tx.ID, rc.order, rc.requestedSpotBTC())
	if err != nil {
		return err
	}
	ctx, cancel := exchangeStepsContext(cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding))
	defer cancel()
	if _, err := s.purchase(ctx); err != nil {
		return s.end(err)
	}
	_, err = s.finish(ctx, rc.lndAddr, settlement)
	return err
}

// exchangeStepsContext is not cut short by a closed browser tab or a restart signal,
// so a purchase always gets the chance to be hedged.
func exchangeStepsContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
}

// ResumeExchangeTrade is the background check of a trade whose DEX has no worker of
// its own.
func (tf *TradeFlow) ResumeExchangeTrade(ctx context.Context, tx *db.Transaction) error {
	if tf.store == nil {
		return errors.New("tradeflow: recovery requires a transaction store")
	}
	err := tf.resumeExchangeSteps(ctx, tx)
	var step *stepError
	switch {
	case errors.Is(err, cexaccount.ErrNothingBought):
		return retireUnspentRow(tf.store, tx.ID, err)
	case errors.As(err, &step):
		return nil // Saved on the trade, and the operator was told.
	}
	return err
}
