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

// retireUnspentRow ends a trade whose spot buy provably bought nothing. Nothing
// is owed or held, so it needs neither a review nor a settlement statement.
func retireUnspentRow(store transactionStore, id uint, cause error) error {
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.SetStatus(db.StatusCexTradeflowNeedsReview, cause.Error())
		tx.TransactionComplete = true
	})
}

// applyPurchase records the BTC that was bought.
func applyPurchase(tx *db.Transaction, meta *db.DexOfferMeta, spot *cexaccount.SpotOrderResult) error {
	details, err := bundleCexDetails(spot, nil, nil)
	if err != nil {
		return err
	}
	tx.CexTransactionDetails = details
	tx.CexBitcoinAmount = spot.Execution.FilledBTC
	tx.CexTransactionTimestamp = time.Now().UTC()
	if meta.PurchaseSentAt != nil {
		tx.CexTransactionTimestamp = *meta.PurchaseSentAt
	}
	tx.CexTransactionFee = spot.FeeInCurrency(tx.FiatCurrency)
	return nil
}

// applyHedge records the open hedge. Only StatusCexTradeSuccessful allows the transfer.
func applyHedge(tx *db.Transaction, meta *db.DexOfferMeta, order Order, spot *cexaccount.SpotOrderResult, hedge *cexaccount.HedgeOpenResult, status db.TransactionStatus, reason string) error {
	details, err := bundleCexDetails(spot, hedge, nil)
	if err != nil {
		return err
	}
	hedgeOpen, err := json.Marshal(hedge)
	if err != nil {
		return fmt.Errorf("marshal hedge open details: %w", err)
	}
	if status == db.StatusCexTradeSuccessful && meta.Transfer == nil {
		meta.Transfer = &db.TransferLog{}
	}
	tx.SetStatus(status, reason)
	tx.CexHedgingPosition = db.CexExchangeFromProvider(hedgeVenueToCex(order.HedgeVenue))
	tx.CexTransactionDetails = details
	tx.CexCounterPositionOpenDetails = hedgeOpen
	return nil
}

// applyTransfer records the transfer as the last exchange step, so the worker of the
// DEX can take over.
func applyTransfer(tx *db.Transaction, meta *db.DexOfferMeta, order Order, receipts cexDetailsBundle, transfer *WithdrawalResult, target, settlement string) error {
	details, err := bundleCexDetails(receipts.Spot, receipts.Hedge, transfer)
	if err != nil {
		return err
	}
	if meta.TradeflowOrder, err = json.Marshal(order); err != nil {
		return fmt.Errorf("marshal tradeflow order snapshot: %w", err)
	}
	now := time.Now().UTC()
	meta.TradeflowAt = &now
	meta.CexWithdrawal = &db.CexWithdrawalMeta{WithdrawalID: transfer.WithdrawalID, ClientRequestID: transfer.ClientRequestID, Provider: transfer.Provider}
	if meta.BisqExecution == nil {
		meta.BisqExecution = order.BisqPlan
	}
	if meta.BisqExecution != nil {
		meta.BisqExecution.Stage = db.BisqStageFundingInitiated
	}
	tx.SetStatus(db.StatusCexCryptoWithdrawalInitiated, "")
	tx.CexTransactionDetails = details
	tx.CexBitcoinAmount = transfer.AmountBTC
	if tx.DexOfferID == "" {
		tx.DexOfferID = strings.TrimSpace(order.OfferID)
	}
	applyWithdrawTarget(tx, meta, target, settlement)
	return nil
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
	if details, err := decodeRefillDetails(tx.BTCPoolRefillDetails); err == nil && len(details.Attempts) > 0 {
		last := details.Attempts[len(details.Attempts)-1]
		if res.SpotBuy == nil {
			res.SpotBuy = details.bought()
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
