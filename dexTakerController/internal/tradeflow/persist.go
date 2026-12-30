package tradeflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
)

// applyWithdrawTarget records the CEX withdrawal target on the row (and the hub address
// in meta) according to the route: the LND hub address for hub/swap routes, or the
// direct DEX-wallet destination (bisq v1) for the direct route.
func applyWithdrawTarget(tx *db.Transaction, meta *db.DexOfferMeta, target string, settlement string) {
	target = strings.TrimSpace(target)
	if settlement == "onchain_hub" || settlement == "onchain_swap" {
		tx.HubAddress = target
		if meta != nil {
			meta.LNDReceiveAddress = target
		}
		return
	}
	tx.DestinationAddress = target
}

// transactionStore persists mm transaction rows as the tradeflow progresses.
// Each irreversible CEX step is recorded immediately so a half-finished cycle is
// recoverable from the database rather than living only in an in-flight request.
type transactionStore interface {
	db.ExecutionStore
	TradeGate
	CreateTransaction(tx *db.Transaction) error
	UpdateTransaction(tx *db.Transaction) error
}

// createTradeflowRow creates (or reuses, when order.TransactionID is set) the
// transaction row before the spot buy, at StatusCexTradeflowStarted. Returning the
// row ID early gives the rest of the flow a stable idempotency key.
func createTradeflowRow(store transactionStore, order Order, target string, settlement string) (uint, error) {
	offerID := strings.TrimSpace(order.OfferID)
	dexSlug := strings.TrimSpace(order.Dex)

	selectedOffer := order.SelectedOffer
	if len(selectedOffer) == 0 {
		selectedOffer, _ = json.Marshal(map[string]any{
			"offer_id": offerID,
			"exchange": dexSlug,
		})
	}
	now := time.Now().UTC()
	// Snapshot the order so the recovery worker can rebuild it from the row alone.
	orderSnapshot, err := json.Marshal(order)
	if err != nil {
		return 0, fmt.Errorf("marshal tradeflow order snapshot: %w", err)
	}
	meta := db.DexOfferMeta{
		SelectedOffer:  selectedOffer,
		ResolvedRoute:  order.ResolvedRoute,
		TradeflowAt:    &now,
		TradeflowOrder: orderSnapshot,
		BisqExecution:  order.BisqPlan,
	}

	fiatCurrency := strings.TrimSpace(order.FiatCurrency)
	if fiatCurrency == "" {
		fiatCurrency = "EUR"
	}

	tx := &db.Transaction{
		Direction:            "bid",
		FiatAmount:           order.FiatAmount,
		FiatCurrency:         fiatCurrency,
		PaymentMethod:        strings.TrimSpace(order.PaymentMethod),
		Cex:                  db.CexExchangeFromProvider(order.Provider),
		Dex:                  db.DexPlatformFromSlug(dexSlug),
		Status:               db.StatusCexTradeflowStarted,
		TradeMode:            order.TradeMode,
		DexOfferID:           offerID,
		BTCRequiredLiquidity: order.RequiredBTCLiquidity,
	}
	if isRoboOrder(order) {
		tx.TradeMode = order.TradeMode
		tx.BTCRequiredLiquidity = order.RequiredBTCLiquidity
	}
	applyWithdrawTarget(tx, &meta, target, settlement)

	dexOfferJSON, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return 0, err
	}
	tx.DexOfferCreation = dexOfferJSON

	if order.TransactionID > 0 {
		existing, err := store.GetTransaction(order.TransactionID)
		if err != nil {
			return 0, err
		}
		if strings.EqualFold(order.Dex, "robosats") {
			if !matchesRoboSatsAdmission(existing, order) {
				return 0, fmt.Errorf("RoboSats transaction has already started or is not the admitted offer")
			}
			tx.DexOfferDBID = existing.DexOfferDBID
		} else if hasFinancialReceipt(existing) {
			return 0, fmt.Errorf("transaction already has financial activity")
		}
		tx.ID = existing.ID
		tx.CreatedAt, tx.UpdatedAt = existing.CreatedAt, existing.UpdatedAt
		if err := store.UpdateTransaction(tx); err != nil {
			return 0, err
		}
		return tx.ID, nil
	}
	if err := store.CreateTransaction(tx); err != nil {
		return 0, err
	}
	return tx.ID, nil
}

// mutateRow loads the row, applies mutate, and saves it. Loading first preserves
// columns written by earlier steps (UpdateTransaction saves the whole row).
func mutateRow(store transactionStore, id uint, mutate func(*db.Transaction)) error {
	existing, err := store.GetTransaction(id)
	if err != nil {
		return err
	}
	mutate(existing)
	return store.UpdateTransaction(existing)
}

// Keep any exchange receipt for the operator, without promoting a provisional
// amount to the trade's confirmed BTC balance.
func parkUnconfirmedSpot(store transactionStore, id uint, spot *cexaccount.SpotOrderResult) error {
	details, err := bundleCexDetails(spot, nil, nil)
	if err != nil {
		return err
	}
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.CexTransactionDetails = details
		tx.SetStatus(db.StatusCexTradeflowNeedsReview, "spot order has no confirmed final fill; reconcile before continuing")
	})
}

// retireUnspentRow ends a trade whose spot buy provably bought nothing. Nothing
// is owed or held, so it needs neither a review nor a settlement statement.
func retireUnspentRow(store transactionStore, id uint, cause error) error {
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.SetStatus(db.StatusCexTradeflowNeedsReview, cause.Error())
		tx.TransactionComplete = true
	})
}

// recordSpotBuy persists the spot fill immediately after it succeeds.
func recordSpotBuy(store transactionStore, id uint, spot *cexaccount.SpotOrderResult, filledBTC float64) error {
	details, err := bundleCexDetails(spot, nil, nil)
	if err != nil {
		return err
	}
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.CexTransactionDetails = details
		tx.CexBitcoinAmount = filledBTC
		tx.CexTransactionTimestamp = time.Now().UTC()
		tx.CexTransactionFee = spot.FeeInCurrency(tx.FiatCurrency)
	})
}

// recordHedge persists the hedge immediately after it opens, advancing the row to
// StatusCexTradeSuccessful (spot + hedge done, withdrawal not yet sent).
func recordHedge(store transactionStore, id uint, order Order, spot *cexaccount.SpotOrderResult, hedge *cexaccount.HedgeOpenResult) error {
	return saveHedge(store, id, order, spot, hedge, db.StatusCexTradeSuccessful, "")
}

// recordReviewHedge keeps the open hedge on a trade whose spot fill cannot be
// used. The review status stops recovery from continuing to the withdrawal.
func recordReviewHedge(store transactionStore, id uint, order Order, spot *cexaccount.SpotOrderResult, hedge *cexaccount.HedgeOpenResult, reason string) error {
	return saveHedge(store, id, order, spot, hedge, db.StatusCexTradeflowNeedsReview, reason)
}

func saveHedge(store transactionStore, id uint, order Order, spot *cexaccount.SpotOrderResult, hedge *cexaccount.HedgeOpenResult, status db.TransactionStatus, reason string) error {
	if hedge == nil {
		return fmt.Errorf("record hedge: no hedge result to persist")
	}
	details, err := bundleCexDetails(spot, hedge, nil)
	if err != nil {
		return err
	}
	hedgeOpen, err := json.Marshal(hedge)
	if err != nil {
		return fmt.Errorf("marshal hedge open details: %w", err)
	}
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.SetStatus(status, reason)
		tx.CexHedgingPosition = db.CexExchangeFromProvider(hedgeVenueToCex(order.HedgeVenue))
		tx.CexTransactionDetails = details
		tx.CexCounterPositionOpenDetails = hedgeOpen
	})
}

// recordHedgeAttempt durably logs one hedge placement attempt on the row BEFORE
// the order is sent (or attaches the venue's order id to an already-logged
// attempt when orderID is set). The log is what lets recovery reconcile by
// order id; without it a timed-out placement is unattributable, so callers
// must park the trade when this write fails.
func recordHedgeAttempt(store transactionStore, id uint, attempt db.HedgeAttemptMeta) error {
	if strings.TrimSpace(attempt.ClientOrderID) == "" {
		return fmt.Errorf("record hedge attempt: client order id is required")
	}
	if strings.TrimSpace(attempt.At) == "" {
		attempt.At = time.Now().UTC().Format(time.RFC3339)
	}
	tx, err := store.GetTransaction(id)
	if err != nil {
		return err
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	updated := false
	for i := range meta.HedgeAttempts {
		if strings.EqualFold(strings.TrimSpace(meta.HedgeAttempts[i].ClientOrderID), strings.TrimSpace(attempt.ClientOrderID)) {
			if strings.TrimSpace(attempt.OrderID) != "" {
				meta.HedgeAttempts[i].OrderID = strings.TrimSpace(attempt.OrderID)
			}
			if strings.TrimSpace(attempt.Venue) != "" {
				meta.HedgeAttempts[i].Venue = strings.TrimSpace(attempt.Venue)
			}
			if strings.TrimSpace(attempt.Instrument) != "" {
				meta.HedgeAttempts[i].Instrument = strings.TrimSpace(attempt.Instrument)
			}
			if attempt.Account != nil && attempt.Account.IsPinned() {
				meta.HedgeAttempts[i].Account = attempt.Account
			}
			updated = true
			break
		}
	}
	if !updated {
		meta.HedgeAttempts = append(meta.HedgeAttempts, attempt)
	}
	tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	return store.UpdateTransaction(tx)
}

// hedgeAttempts loads the durable hedge attempt log from a row.
func hedgeAttempts(tx *db.Transaction) []db.HedgeAttemptMeta {
	if tx == nil {
		return nil
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return nil
	}
	return meta.HedgeAttempts
}

// markHedgeFailed records that the spot filled but the hedge could not be opened or
// confirmed after retries — the account holds unhedged BTC and needs manual review.
func markHedgeFailed(store transactionStore, id uint, spot *cexaccount.SpotOrderResult, cause error) error {
	details, err := bundleCexDetails(spot, nil, nil)
	if err != nil {
		return err
	}
	return mutateRow(store, id, func(tx *db.Transaction) {
		reason := "counter-hedge could not be opened or confirmed"
		if cause != nil {
			reason = cause.Error()
		}
		tx.SetStatus(db.StatusHedgeFailedNeedsReview, reason)
		tx.CexTransactionDetails = details
	})
}

// recordWithdrawal persists the withdrawal as the final tradeflow step, advancing
// the row to StatusCexCryptoWithdrawalInitiated and writing offer linkage so the
// downstream dexrelay worker can take over.
func recordWithdrawal(store transactionStore, id uint, order Order, spot *cexaccount.SpotOrderResult, hedge *cexaccount.HedgeOpenResult, result *Result, target string, settlement string) error {
	if result == nil || result.Withdrawal == nil {
		return fmt.Errorf("withdrawal result is required")
	}
	offerID := strings.TrimSpace(order.OfferID)
	dexSlug := strings.TrimSpace(order.Dex)

	selectedOffer := order.SelectedOffer
	if len(selectedOffer) == 0 {
		selectedOffer, _ = json.Marshal(map[string]any{
			"offer_id": offerID,
			"exchange": dexSlug,
		})
	}
	now := time.Now().UTC()
	orderSnapshot, err := json.Marshal(order)
	if err != nil {
		return fmt.Errorf("marshal tradeflow order snapshot: %w", err)
	}
	addr := strings.TrimSpace(target)
	if addr == "" {
		addr = strings.TrimSpace(result.Withdrawal.WalletAddress)
	}

	details, err := bundleCexDetails(spot, hedge, result.Withdrawal)
	if err != nil {
		return err
	}

	return mutateRow(store, id, func(tx *db.Transaction) {
		existingMeta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
		meta := db.DexOfferMeta{
			SelectedOffer: selectedOffer,
			ResolvedRoute: order.ResolvedRoute,
			CexWithdrawal: &db.CexWithdrawalMeta{
				WithdrawalID:    result.Withdrawal.WithdrawalID,
				ClientRequestID: result.Withdrawal.ClientRequestID,
				Provider:        result.Withdrawal.Provider,
			},
			TradeflowAt:    &now,
			TradeflowOrder: orderSnapshot,
			BisqExecution:  existingMeta.BisqExecution,
			HedgeAttempts:  existingMeta.HedgeAttempts,
		}
		if meta.BisqExecution == nil {
			meta.BisqExecution = order.BisqPlan
		}
		if meta.BisqExecution != nil {
			meta.BisqExecution.Stage = db.BisqStageFundingInitiated
		}
		if settlement == "onchain_hub" || settlement == "onchain_swap" {
			meta.LNDReceiveAddress = addr
		}
		dexOfferJSON, marshalErr := db.MarshalDexOfferCreation(meta)
		if marshalErr != nil {
			return
		}
		tx.SetStatus(db.StatusCexCryptoWithdrawalInitiated, "")
		tx.CexTransactionDetails = details
		tx.CexBitcoinAmount = result.Withdrawal.AmountBTC
		tx.DexOfferCreation = dexOfferJSON
		if tx.DexOfferID == "" {
			tx.DexOfferID = offerID
		}
		applyWithdrawTarget(tx, &meta, addr, settlement)
	})
}

func hasFinancialReceipt(tx *db.Transaction) bool {
	if tx == nil {
		return false
	}
	if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err != nil || meta.TakeIntent != nil || meta.Execution != nil || meta.ReleaseIntent != nil {
		return true
	}
	if tx.CexBitcoinAmount > 0 || len(tx.CexTransactionDetails) > 0 || len(tx.CexToDexWithdrawalTxDetails) > 0 {
		return true
	}
	switch tx.Status {
	case db.StatusCexTradeflowStarted, db.StatusHedgelessTradeStarted:
		return false
	default:
		return true
	}
}

// executionState classifies a persisted row for idempotent admission: fresh
// rows may proceed to financial steps, complete rows replay their recorded
// result, and owned rows (partial receipts, parked, or in-flight) must never
// re-execute.
type executionState int

const (
	stateFresh executionState = iota
	stateComplete
	stateOwned
)

// classifyExecution sorts a persisted trade into fresh/complete/owned. A row
// is complete only when Run's own terminal write is present: the withdrawal
// leg for hedgefull, the DEX-taken status for hedgeless. Anything with
// receipts short of that is owned (in-flight, parked, or half-finished) and
// must be reconciled, never re-driven.
func classifyExecution(tx *db.Transaction) (executionState, *Result) {
	if tx == nil || !hasFinancialReceipt(tx) {
		return stateFresh, nil
	}
	switch tx.Status {
	case db.StatusDexPositionTaken, db.StatusDexFiatHasArrived, db.StatusDexPositionReleased:
		return stateComplete, replayResultFromRow(tx)
	}
	var bundle struct {
		Withdrawal *WithdrawalResult `json:"withdrawal"`
	}
	if err := json.Unmarshal(tx.CexTransactionDetails, &bundle); err == nil && bundle.Withdrawal != nil {
		return stateComplete, replayResultFromRow(tx)
	}
	return stateOwned, nil
}

// replayResultFromRow rebuilds the Run result from the row's persisted legs so
// a retried execution returns the recorded outcome instead of trading again.
// Legs that were never recorded stay nil; the transaction id is always set.
func replayResultFromRow(tx *db.Transaction) *Result {
	res := &Result{TransactionID: tx.ID, TradeMode: tx.TradeMode}
	var bundle struct {
		Spot       *cexaccount.SpotOrderResult `json:"spot"`
		Hedge      *cexaccount.HedgeOpenResult `json:"hedge"`
		Withdrawal *WithdrawalResult           `json:"withdrawal"`
	}
	if err := json.Unmarshal(tx.CexTransactionDetails, &bundle); err == nil {
		res.SpotBuy, res.Hedge, res.Withdrawal = bundle.Spot, bundle.Hedge, bundle.Withdrawal
	}
	if len(tx.CexToDexWithdrawalTxDetails) > 0 {
		var relay db.CexToDexRelayDetails
		if err := json.Unmarshal(tx.CexToDexWithdrawalTxDetails, &relay); err == nil &&
			(strings.TrimSpace(relay.TxID) != "" || strings.TrimSpace(relay.PaymentHash) != "") {
			res.DEXFunding = &DEXFundingResult{
				Exchange:    string(tx.Dex),
				Method:      relay.PaymentMethod,
				AmountBTC:   float64(relay.AmountSat) / 1e8,
				TxID:        relay.TxID,
				PaymentHash: relay.PaymentHash,
				Destination: relay.DepositAddress,
				Status:      "funded",
			}
		}
	}
	if details := decodeRefillDetails(tx.BTCPoolRefillDetails); len(details.Attempts) > 0 {
		last := details.Attempts[len(details.Attempts)-1]
		if res.SpotBuy == nil {
			res.SpotBuy = last.Spot
		}
		if res.Withdrawal == nil {
			res.Withdrawal = last.Withdrawal
		}
		res.PoolRefill = &PoolRefillResult{
			TargetBTC: tx.BTCPoolTargetBTC,
			Status:    tx.BTCPoolRefillStatus,
			Attempt:   last.Attempt,
		}
	}
	return res
}

// bundleCexDetails serializes the spot/hedge/withdrawal outcomes known so far into
// the CexTransactionDetails JSON column. nil legs are omitted.
func bundleCexDetails(spot *cexaccount.SpotOrderResult, hedge *cexaccount.HedgeOpenResult, withdrawal *WithdrawalResult) (json.RawMessage, error) {
	bundle := map[string]any{}
	if spot != nil {
		bundle["spot"] = spot
	}
	if hedge != nil {
		bundle["hedge"] = hedge
	}
	if withdrawal != nil {
		bundle["withdrawal"] = withdrawal
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		return nil, fmt.Errorf("marshal cex transaction details: %w", err)
	}
	return raw, nil
}

func hedgeVenueToCex(venue string) string {
	venue = strings.TrimSpace(venue)
	if idx := strings.Index(venue, "_"); idx > 0 {
		return venue[:idx]
	}
	return venue
}
