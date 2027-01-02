package bisqexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type DurableStore interface {
	tradeflow.TradeGate
	tradeflow.FirstSpendGate
	LockExecution(context.Context) (func(), error)
	AcceptBisqQuote(context.Context, string, string, func(*db.BisqExecutionQuote, time.Time) (*db.Transaction, error)) (*db.Transaction, error)
	ClaimBisqRun(context.Context, uint, string) (*db.BisqLease, error)
	RenewBisqLease(context.Context, db.BisqLease) error
	ReleaseBisqLease(context.Context, db.BisqLease) error
	BeginBisqAction(context.Context, db.BisqLease, db.BisqAction) (bool, error)
	CompleteBisqAction(context.Context, db.BisqLease, string, json.RawMessage) error
	GetBisqRun(context.Context, uint) (*db.BisqExecutionRun, []db.BisqAction, error)
	ListBisqRuns(context.Context) ([]db.BisqExecutionRun, error)
	ParkBisqRun(context.Context, db.BisqLease, string) error
	AbortUnspentBisqSpot(context.Context, db.BisqLease, string) error
	FinishBisqRun(context.Context, db.BisqLease) error
}

type StepRunner interface {
	BisqReady(context.Context, tradeflow.Order) error
	NextBisqStep(context.Context, tradeflow.Order, []db.BisqAction) (*tradeflow.BisqStep, error)
}

func acceptedRow(q *db.BisqExecutionQuote, key string, now time.Time, admitted tradeflow.Order) (*db.Transaction, error) {
	plan, order, err := planFromQuote(q)
	if err != nil {
		return nil, err
	}
	plan.Stage = db.BisqStageAccepted
	plan.DeadlineAt = now.Add(acceptedDeadline)
	plan.IdempotencyKey = key
	order.BisqPlan = plan
	order.MinProfitMinor = admitted.MinProfitMinor
	order.SpotBinding = admitted.SpotBinding
	order.FiatAccountID = admitted.FiatAccountID
	snapshot, err := json.Marshal(order)
	if err != nil {
		return nil, err
	}
	meta := db.DexOfferMeta{SelectedOffer: q.SelectedOffer, ResolvedRoute: order.ResolvedRoute, TradeflowAt: &now, TradeflowOrder: snapshot, BisqExecution: plan}
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return nil, err
	}
	status := db.StatusCexTradeflowStarted
	refillStatus := ""
	if q.TradeMode == "hedgeless_double_collateral" {
		status = db.StatusHedgelessTradeStarted
		refillStatus = "pending"
	}
	return &db.Transaction{Direction: "bid", FiatAmount: plan.FiatAmount, FiatCurrency: order.FiatCurrency, PaymentMethod: q.PaymentMethod,
		Cex: db.CexExchangeFromProvider(order.Provider), Dex: db.DexBisq, Status: status, DexOfferID: q.OfferID, TradeMode: q.TradeMode,
		BTCRequiredLiquidity: order.RequiredBTCLiquidity, BTCPoolRefillStatus: refillStatus, DestinationAddress: plan.FundingAddress, DexOfferCreation: raw}, nil
}

func (s *Service) executeDurable(parent context.Context, id uint) {
	store, ok := s.store.(DurableStore)
	driver, ready := s.runner.(StepRunner)
	if !s.workersEnabled || !ok || !ready || id == 0 {
		return
	}
	run, _, err := store.GetBisqRun(parent, id)
	if err != nil || run == nil || run.Version != db.BisqExecutionVersion || run.Stage == db.BisqStageTaken || run.Stage == db.BisqStageReviewRequired {
		return
	}
	lease, err := store.ClaimBisqRun(parent, id, uuid.NewString())
	if err != nil {
		return
	}
	leaseCtx, cancel := context.WithCancel(parent)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				if err := store.RenewBisqLease(leaseCtx, *lease); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-heartbeatDone
		cleanup, stop := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer stop()
		_ = store.ReleaseBisqLease(cleanup, *lease)
	}()
	parkAs := func(title, reason string) {
		if err := store.ParkBisqRun(leaseCtx, *lease, reason); err != nil {
			slog.Error("bisq: park execution", "transaction_id", id, "error", err)
			return
		}
		if s.anomaly != nil && s.anomaly.Enabled() {
			notifyCtx, stop := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
			defer stop()
			if err := s.anomaly.NotifyAnomaly(notifyCtx, "bisq", fmt.Sprintf("tx-%d", id), title, reason); err != nil {
				slog.Warn("bisq: park anomaly notification failed", "transaction_id", id, "error", err)
			}
		}
	}
	park := func(reason string) { parkAs("Bisq execution parked for manual review", reason) }
	// A spot buy that provably bought nothing leaves nothing to review.
	retireUnspent := func(cause error) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer cancel()
		if err := store.AbortUnspentBisqSpot(cleanup, *lease, cause.Error()); err != nil {
			slog.Error("bisq: cannot retire unused spot admission", "transaction_id", id, "error", err)
			return err
		}
		return nil
	}
	withExecLock := func(fn func() error) error {
		unlock, lockErr := store.LockExecution(leaseCtx)
		if lockErr != nil {
			return lockErr
		}
		defer unlock()
		return fn()
	}
	tx, err := s.store.GetTransaction(id)
	if err != nil {
		return
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil || meta.BisqExecution == nil || meta.BisqExecution.Version != 2 {
		park("legacy or unreadable execution; explicit reconciliation required")
		return
	}
	var order tradeflow.Order
	if err = json.Unmarshal(meta.TradeflowOrder, &order); err != nil {
		park("unreadable order snapshot")
		return
	}
	order.TransactionID = id
	ctx := cexaccount.WithRecordedSpot(leaseCtx, order.SpotBinding)
	order.BisqPlan = meta.BisqExecution
	// The database deadline is authoritative, not a stale JSON snapshot.
	order.BisqPlan.DeadlineAt = run.DeadlineAt
	// A bounded burst advances ready steps; waiting does not hold a goroutine or
	// HTTP request. The next tick resumes from the action ledger.
	for n := 0; n < 16; n++ {
		_, actions, err := store.GetBisqRun(ctx, id)
		if err != nil {
			return
		}
		takeConfirmed := false
		spotConfirmed := false
		spent := false
		for i := range actions {
			if actions[i].State == "confirmed" && actions[i].Kind != "pretrade_check" {
				spent = true
			}
			if actions[i].Kind == "spot_buy" && actions[i].State == "confirmed" {
				spotConfirmed = true
			}
			if actions[i].Kind == "take" && actions[i].State == "confirmed" {
				takeConfirmed = true
				break
			}
		}
		step, err := driver.NextBisqStep(ctx, order, actions)
		if errors.Is(err, tradeflow.ErrBisqWaiting) {
			// A funding wait has no next action, so it never reaches the
			// spending deadline check below. Funds may already be in transit.
			if !takeConfirmed && !s.now().Before(run.DeadlineAt) {
				park("Bisq funding confirmation deadline expired. Reconcile the transfer and any open hedge before continuing.")
			}
			return
		}
		if err != nil {
			if isTransientReconcileErr(err) && (takeConfirmed || s.now().Before(run.DeadlineAt)) {
				slog.Warn("bisq: transient step-resolution error; will retry on next tick", "transaction_id", id, "error", err)
				return
			}
			park(err.Error())
			return
		}
		if step == nil {
			if err := withExecLock(func() error {
				if err := store.FinishBisqRun(ctx, *lease); err != nil {
					return err
				}
				if s.OnTaken != nil {
					s.OnTaken(ctx, id)
				}
				return nil
			}); err != nil {
				if !errors.Is(err, db.ErrExecutionBusy) {
					slog.Error("bisq: finish", "error", err)
				}
			}
			return
		}
		if step.Kind == "" || step.Perform == nil || !json.Valid(step.Request) || string(step.Request) == "null" {
			park("invalid Bisq action definition")
			return
		}
		var previous *db.BisqAction
		for i := range actions {
			if actions[i].Kind == step.Kind {
				previous = &actions[i]
				break
			}
		}
		if previous != nil {
			if !sameRequest(previous.Request, step.Request) {
				park("immutable action request changed: " + step.Kind)
				return
			}
			if previous.State != "intent" {
				park("invalid action transition: " + step.Kind)
				return
			}
			// Reconcile even after the spending deadline; never Perform an old intent.
			if step.Reconcile == nil {
				park("ambiguous " + step.Kind + "; no safe reconciliation available")
				return
			}
			var waiting, completeFailed, retired bool
			lockErr := withExecLock(func() error {
				receipt, recErr := step.Reconcile(ctx, *previous)
				if errors.Is(recErr, tradeflow.ErrBisqWaiting) {
					waiting = true
					return nil
				}
				if step.Kind == "spot_buy" && errors.Is(recErr, cexaccount.ErrNothingBought) {
					retired = true
					return retireUnspent(recErr)
				}
				if recErr != nil {
					return recErr
				}
				if compErr := store.CompleteBisqAction(ctx, *lease, step.Kind, receipt); compErr != nil {
					completeFailed = true
					return compErr
				}
				return nil
			})
			if waiting && !exchangeStep(step.Kind) && !takeConfirmed && !s.now().Before(run.DeadlineAt) {
				park("Bisq " + step.Kind + " still working at the execution deadline. Reconcile the original order and exposure before continuing.")
				return
			}
			if errors.Is(lockErr, db.ErrExecutionBusy) || waiting || completeFailed || retired {
				return
			}
			if lockErr != nil {
				if exchangeStep(step.Kind) {
					if title, stop := tradeflow.NeedsOperator(lockErr); stop {
						parkAs(title, lockErr.Error())
						return
					}
					slog.Warn("bisq: exchange step not saved; will retry on next tick", "transaction_id", id, "kind", step.Kind, "error", lockErr)
					return
				}
				if isTransientReconcileErr(lockErr) && (takeConfirmed || s.now().Before(run.DeadlineAt)) {
					slog.Warn("bisq: transient reconcile error; will retry on next tick", "transaction_id", id, "kind", step.Kind, "error", lockErr)
					return
				}
				park("reconcile " + step.Kind + ": " + lockErr.Error())
				return
			}
			continue
		}
		// The deadline limits new spending. A hedge only protects BTC that was
		// already bought, so it must still open; the next step then parks.
		protective := step.Kind == "open_hedge" && spotConfirmed
		if !takeConfirmed && !protective && !s.now().Before(run.DeadlineAt) {
			park("accepted Bisq execution deadline expired." + exposureDetail(actions))
			return
		}
		if err := store.RenewBisqLease(ctx, *lease); err != nil {
			return
		}
		var performDone bool
		lockErr := withExecLock(func() error {
			if !spent && step.Kind != "pretrade_check" {
				if !s.enabled {
					return nil
				}
				if err := tradeflow.CheckFirstSpend(ctx, store, order); err != nil {
					slog.Warn("bisq: first spend deferred", "transaction_id", id, "error", err)
					return nil
				}
			}
			action := db.BisqAction{TransactionID: id, Kind: step.Kind, ExternalKey: fmt.Sprintf("bisq-%d-%s", id, step.Kind), Request: step.Request}
			created, beginErr := store.BeginBisqAction(ctx, *lease, action)
			if errors.Is(beginErr, db.ErrBisqExpired) {
				park(beginErr.Error())
				return nil
			}
			if beginErr != nil || !created {
				return nil
			}
			if ctx.Err() != nil {
				return nil
			}
			// Adapters also enforce the deadline at the venue boundary. Cancellation
			// alone cannot undo an external request whose response was lost.
			// Once the Bisq offer is already taken, post-take steps (e.g. hedgeless
			// refill) use a bounded call timeout rather than the offer-take deadline.
			// The same applies to a hedge for BTC that was already bought.
			var actionCtx context.Context
			var stop context.CancelFunc
			if takeConfirmed || protective {
				actionCtx, stop = context.WithTimeout(ctx, 3*time.Minute)
			} else {
				actionCtx, stop = context.WithDeadline(ctx, run.DeadlineAt)
			}
			receipt, perfErr := step.Perform(actionCtx, action.ExternalKey)
			stop()
			if perfErr != nil {
				if step.Kind == "spot_buy" && errors.Is(perfErr, cexaccount.ErrNothingBought) {
					return retireUnspent(perfErr)
				}
				if title, stop := tradeflow.NeedsOperator(perfErr); stop {
					parkAs(title, perfErr.Error())
					return nil
				}
				// The persisted intent is deliberately retained. A later worker must
				// reconcile the request, even when this error looks like a transport failure.
				slog.Warn("bisq: action needs reconciliation", "transaction_id", id, "kind", step.Kind, "error", perfErr)
				return nil
			}
			if compErr := store.CompleteBisqAction(ctx, *lease, step.Kind, receipt); compErr != nil {
				return nil
			}
			performDone = true
			return nil
		})
		if errors.Is(lockErr, db.ErrExecutionBusy) || !performDone {
			return
		}
	}
}

// exchangeStep reports whether the code that all DEXes share runs this step, from the
// purchase to the transfer. It has its own time limits and stops the trade itself.
func exchangeStep(kind string) bool {
	return kind == "spot_buy" || kind == "open_hedge" || kind == "cex_withdraw"
}

// exposureDetail tells the operator what a parked run left on the exchange.
func exposureDetail(actions []db.BisqAction) string {
	var bought, hedged float64
	withdrawn := false
	for _, a := range actions {
		if a.State != "confirmed" {
			withdrawn = withdrawn || a.Kind == "cex_withdraw"
			continue
		}
		switch a.Kind {
		case "spot_buy":
			var r struct {
				FilledBTC float64 `json:"filled_btc"`
			}
			if json.Unmarshal(a.Receipt, &r) == nil {
				bought = r.FilledBTC
			}
		case "open_hedge":
			var r struct {
				Hedge struct {
					BTCNotional float64 `json:"btc_notional"`
				} `json:"hedge"`
			}
			if json.Unmarshal(a.Receipt, &r) == nil {
				hedged = r.Hedge.BTCNotional
			}
		case "cex_withdraw":
			withdrawn = true
		}
	}
	switch {
	case bought <= 0:
		return ""
	case hedged <= 0:
		return fmt.Sprintf(" UNHEDGED: %.8f BTC was bought and no hedge is confirmed. Check the futures account, then sell or hedge it", bought)
	case withdrawn:
		return fmt.Sprintf(" %.8f BTC was bought and a %.8f BTC short is open. The withdrawal was already started; reconcile it before closing the short", bought, hedged)
	default:
		return fmt.Sprintf(" %.8f BTC was bought and a %.8f BTC short is open. Nothing was withdrawn. Sell the BTC and close the short together", bought, hedged)
	}
}

func sameRequest(a, b json.RawMessage) bool {
	var left, right any
	// UseNumber avoids equating distinct integer amounts above 2^53.
	decode := func(raw json.RawMessage, dst *any) error {
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		return decoder.Decode(dst)
	}
	return decode(a, &left) == nil && decode(b, &right) == nil && reflect.DeepEqual(left, right)
}

func isTransientReconcileErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted:
			return true
		}
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "502 bad gateway") ||
		strings.Contains(lower, "503 service unavailable") ||
		strings.Contains(lower, "504 gateway timeout") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "resourceexhausted")
}
