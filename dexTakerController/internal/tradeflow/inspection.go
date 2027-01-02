package tradeflow

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
)

// InspectRecovery makes only read calls. It does not interpret missing data as
// absence, persist receipts, change reservations, or run execution steps.
func (tf *TradeFlow) InspectRecovery(ctx context.Context, tx *db.Transaction) []string {
	lines := []string{"Keep the trade reserved until all exchange, wallet and DEX receipts agree. Never repeat an ambiguous submission."}
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		add("Order snapshot unavailable. Reconcile from the original statements.")
		return lines
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	o := rc.order
	meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
	withdrawalKey := fmt.Sprintf("tradeflow-%d", tx.ID)
	if meta.BisqExecution != nil {
		withdrawalKey = ""
		if ledger, ok := tf.store.(interface {
			GetBisqRun(context.Context, uint) (*db.BisqExecutionRun, []db.BisqAction, error)
		}); ok {
			_, actions, err := ledger.GetBisqRun(ctx, tx.ID)
			if err != nil {
				add("Bisq action ledger unavailable.")
			}
			for _, a := range actions {
				add("Bisq %s · %s · %s", a.Kind, a.State, a.ExternalKey)
				if a.Kind == bisqActionCexWithdraw {
					withdrawalKey = a.ExternalKey // Used before transfers were logged.
				}
				if a.Kind == bisqActionPreTradeCheck && a.State == "confirmed" {
					var pre bisqPreTradeReceipt
					if json.Unmarshal(a.Receipt, &pre) == nil {
						o.HedgeAccount = pre.HedgeAccount
						o.HedgeInstrument = pre.HedgeInstrument
					}
				}
			}
		}
	}
	if meta.Transfer != nil && len(meta.Transfer.Attempts) > 0 {
		withdrawalKey = meta.Transfer.Attempts[len(meta.Transfer.Attempts)-1].RequestID
	}
	if tx.BTCPoolRefillStatus != "" {
		add("Pool target %.8f BTC · %s", tx.BTCPoolTargetBTC, tx.BTCPoolRefillStatus)
		if wallet, ok := tf.svc.(hedgelessCEX); ok {
			if btc, err := wallet.LNDPoolBalanceBTC(ctx, o.Dex); err == nil {
				add("Current pool balance %.8f BTC", btc)
			} else {
				add("Pool balance unavailable.")
			}
		}
	}
	if details, _ := decodeRefillDetails(tx.BTCPoolRefillDetails); tx.BTCPoolRefillStatus == refillPending && !details.RetryUntil.IsZero() {
		add("The refill worker tries the purchase again until %s UTC. Last result. %s", details.RetryUntil.Format("2006-01-02 15:04"), details.LastError)
	}
	attempts := append([]db.HedgeAttemptMeta{}, meta.HedgeAttempts...)
	attempts = append(attempts, meta.HedgeCloseAttempts...)
	for _, a := range attempts {
		account := a.Account
		if !account.IsPinned() {
			account = o.HedgeAccount
		}
		instrument := a.Instrument
		if instrument == "" {
			instrument = o.HedgeInstrument
		}
		if !account.IsPinned() || instrument == "" || (a.ClientOrderID == "" && a.OrderID == "") {
			add("Hedge order lacks a pinned identity.")
			continue
		}
		status, e := tf.queryHedgeOrder(ctx, o.HedgeVenue, instrument, a.OrderID, a.ClientOrderID, account)
		if e != nil || status == nil {
			add("Hedge order %s could not be verified.", a.ClientOrderID)
		} else {
			add("%s order %s · %s · %.8f BTC filled", instrument, a.ClientOrderID, status.Status, status.FilledBTC)
		}
	}
	if o.HedgeAccount.IsPinned() && o.HedgeInstrument != "" {
		snap, e := tf.liveHedgePosition(ctx, o.HedgeVenue, o.HedgeInstrument, o.HedgeAccount)
		if e != nil || snap == nil {
			add("Live position unavailable.")
		} else {
			add("Live %s position · %s %.8f BTC", o.HedgeInstrument, snap.Side, snap.SizeBTC)
		}
	} else if o.HedgeVenue != "" {
		add("No pinned hedge account and instrument. Check the original account manually.")
	}
	if o.SpotBinding == nil {
		add("No pinned spot account. Check statements manually.")
		return lines
	}
	ctx = cexaccount.WithSpotBinding(ctx, o.SpotBinding)
	if svc, ok := tf.svc.(interface {
		Balances(context.Context, string) (*cexaccount.BalancesResponse, error)
	}); ok {
		balances, e := svc.Balances(ctx, o.Provider)
		if e != nil || balances == nil || balances.Bitcoin == nil {
			add("Spot BTC balance unavailable.")
		} else {
			add("Spot BTC · %.8f available of %.8f total", balances.Bitcoin.Available, balances.Bitcoin.Total)
		}
	}
	spotKey := spotClientOrderID(tx.ID)
	spot, wd, target := rc.bundle.Spot, rc.bundle.Withdrawal, rc.lndAddr
	if isHedgeless(tx) {
		details, _ := decodeRefillDetails(tx.BTCPoolRefillDetails)
		if len(details.Attempts) == 0 {
			add("No replacement purchase recorded. Verify wallet funding and any pending swap.")
			return lines
		}
		last := details.Attempts[len(details.Attempts)-1]
		if last.NothingBought != "" {
			add("Replacement purchase %d bought nothing. %s", last.Attempt, last.NothingBought)
			return lines
		}
		spotKey = refillSpotClientOrderID(tx.ID, last.Attempt)
		if meta.Transfer == nil {
			withdrawalKey = refillTransferID(tx.ID, last.Attempt) // Used before transfers were logged.
		}
		spot, wd, target = last.Spot, last.Withdrawal, details.LNDAddress
	}
	if q, ok := tf.svc.(spotOrderQuerier); ok {
		id := ""
		if spot != nil {
			id = spot.OrderID
		}
		result, e := q.QuerySpotOrder(ctx, o.Provider, o.FiatCurrency, id, spotKey)
		if e != nil || result == nil || result.Execution == nil {
			add("Spot order %s could not be verified.", spotKey)
		} else {
			add("Spot order %s · %s · %.8f BTC filled", spotKey, result.Execution.OrderStatus, result.Execution.FilledBTC)
			spot = result
		}
	}
	var status *cexaccount.WithdrawalStatus
	if wd != nil && wd.WithdrawalID != "" {
		if svc, ok := tf.svc.(withdrawalStatusService); ok {
			status, err = svc.GetWithdrawalStatus(ctx, o.Provider, wd.WithdrawalID, wd.ClientRequestID)
		}
	} else if amount, e := spotWithdrawal(spot, o); e == nil && target != "" && withdrawalKey != "" {
		status, err = tf.svc.WithdrawalAlreadySent(ctx, o.Provider, withdrawalKey, amount, target, withdrawalLookback)
	}
	if err != nil || status == nil {
		add("Withdrawal %s remains unverified. Check the exchange history and destination wallet.", withdrawalKey)
	} else {
		add("Withdrawal %s · %s · chain transaction %s", status.WithdrawalID, status.CexStatus, status.TxHash)
	}
	return lines
}
