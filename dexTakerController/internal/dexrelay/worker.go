package dexrelay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/bisq2"
	lnd "dexTakerController/internal/wallethub"
)

// Worker advances bid-side tradeflow part 2: confirm the CEX withdrawal arrived, take
// the DEX offer, and (on hub/swap routes) relay the BTC on to the DEX destination.
//
// The route decides where the BTC lands and how it is forwarded:
//   - Direct (bisq v1): the CEX withdraws straight into our bisq wallet (the
//     destination); we watch that address and the bisq daemon funds the trade itself —
//     no LND relay.
//   - Hub (bisq2/hodlhodl/peach): the CEX withdraws to our LND hub; we watch the hub,
//     then forward on-chain to the counterparty's per-trade destination.
//   - Swap (robosats): the CEX withdraws to our LND hub; we watch the hub, then pay the
//     offer's hold invoice over Lightning.
type Worker struct {
	OnTaken func(context.Context, uint) // called under execution lock after durable take
	repo    txStore
	cex     interface {
		GetWithdrawalStatus(context.Context, string, string, string) (*cexaccount.WithdrawalStatus, error)
	}
	btc       cexaccount.FundingSource
	taker     offerTaker
	resolver  paymentResolver
	lnd       dexaccount.LNDRelay
	liquidity relayLiquidity
	satPerVb  int64
	anomaly   anomalyAlerter
	alertMu   sync.Mutex
	alerted   map[string]struct{}
}

type anomalyAlerter interface {
	NotifyAnomaly(ctx context.Context, exchange, tradeID, reason, detail string) error
}

// WithAnomalyNotifier wires operator Telegram alerts whenever a relay parks a
// transaction for manual review or observes a failed CEX withdrawal.
func (w *Worker) WithAnomalyNotifier(a anomalyAlerter) *Worker {
	w.anomaly = a
	return w
}

func (w *Worker) notifyReview(tx *db.Transaction, reason, detail string) {
	if w == nil || w.anomaly == nil || tx == nil {
		return
	}
	key := fmt.Sprintf("%d:%s", tx.ID, tx.Status)
	w.alertMu.Lock()
	if w.alerted == nil {
		w.alerted = make(map[string]struct{})
	}
	if _, seen := w.alerted[key]; seen {
		w.alertMu.Unlock()
		return
	}
	w.alerted[key] = struct{}{}
	w.alertMu.Unlock()
	alertCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.anomaly.NotifyAnomaly(alertCtx, string(tx.Dex), fmt.Sprint(tx.ID), reason, detail); err != nil {
		log.Printf("dexrelay: tx %d anomaly alert failed: %v", tx.ID, err)
	}
}

type invoiceDecoder interface {
	DecodeInvoice(context.Context, string) (*lnd.DecodedInvoice, error)
}

type feeRateEstimator interface {
	EstimateFeeRate(ctx context.Context, confTarget int) (int64, error)
}

const (
	relayOnChainConfTarget    = 2
	relayMaxOnChainFeeSatPerV = int64(500)
)

func (w *Worker) resolveOnChainFeeRate(ctx context.Context) (int64, error) {
	if est, ok := w.lnd.(feeRateEstimator); ok {
		rate, err := est.EstimateFeeRate(ctx, relayOnChainConfTarget)
		if err != nil {
			return 0, fmt.Errorf("estimate on-chain fee rate: %w", err)
		}
		if rate < 1 {
			rate = 1
		}
		if rate > relayMaxOnChainFeeSatPerV {
			return 0, fmt.Errorf("estimated on-chain fee rate %d sat/vB exceeds safety cap %d sat/vB", rate, relayMaxOnChainFeeSatPerV)
		}
		return rate, nil
	}
	if w.satPerVb > 0 {
		return w.satPerVb, nil
	}
	return 2, nil
}

// onchainSendFinder and lightningPaymentQuerier reconcile a recorded relay
// intent against LND wallet history. Both are read-only: they never move
// funds. Optional like invoiceDecoder: LND clients without them force the
// worker to park a resumed intent instead of reconciling it.
type onchainSendFinder interface {
	FindLabeledSend(ctx context.Context, address string, amountSat int64, label string) (txid string, found bool, err error)
}
type lightningPaymentQuerier interface {
	LookupLightningPayment(ctx context.Context, paymentHash string) (status string, found bool, err error)
}
type relayLiquidity interface {
	PrepareOutbound(context.Context, string, uint, int64, int64) error
	Release(context.Context, string) error
}

type potentiallyMoneyMovingError interface {
	MayHaveMovedFunds() bool
}

func moneyMayHaveMoved(err error) bool {
	var movement potentiallyMoneyMovingError
	return errors.As(err, &movement) && movement.MayHaveMovedFunds()
}

func liquiditySettlementPending(err error) bool {
	var pending interface{ IsSettlementPending() bool }
	return errors.As(err, &pending) && pending.IsSettlementPending()
}

// txStore is the transaction-row access the worker needs (satisfied by
// *db.TransactionRepository).
type txStore interface {
	db.ExecutionStore
	GetTransactionsByStatuses(statuses []db.TransactionStatus, direction string) ([]db.Transaction, error)
	UpdateTransaction(tx *db.Transaction) error
}

// offerTaker takes a DEX offer and resolves its deposit destination (satisfied by
// *dexaccount.Taker).
type offerTaker interface {
	Take(ctx context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error)
	ResolveDeposit(ctx context.Context, exchange string, execution map[string]any) (string, string, error)
}

type btcSentReporter interface {
	ReportBtcSent(ctx context.Context, exchange, tradeID, proof string) error
}

func reportVenueBtcSent(ctx context.Context, taker offerTaker, exchange string, execution map[string]any, proof string) error {
	if db.DexPlatformFromSlug(exchange) != db.DexBisq2 {
		return nil
	}
	reporter, ok := taker.(btcSentReporter)
	if !ok {
		return fmt.Errorf("bisq2: BTC notification adapter missing")
	}
	tradeID := dexaccount.StringField(execution, "trade_id")
	if tradeID == "" {
		return fmt.Errorf("bisq2: trade_id missing from execution")
	}
	return reporter.ReportBtcSent(ctx, exchange, tradeID, proof)
}

// paymentResolver fetches a structured venue's counterparty fiat details (satisfied by
// *dexaccount.PaymentResolver). Chat venues (Robosats) are handled by the healthcheck, not here,
// because their details arrive over a conversation rather than in the trade object. Optional: a
// nil resolver disables the fetch.
type paymentResolver interface {
	IsStructuredVenue(exchange string) bool
	FetchCounterparty(ctx context.Context, exchange string, execution map[string]any) (json.RawMessage, error)
}

// NewWorker creates a dexrelay worker. resolver may be nil to disable the counterparty
// fiat-detail fetch/share steps.
func NewWorker(
	repo *db.TransactionRepository,
	cex *cexaccount.Service,
	btc *bitcoin.NetworkDataFetcher,
	taker *dexaccount.Taker,
	resolver *dexaccount.PaymentResolver,
) *Worker {
	w := &Worker{
		repo: repo,

		taker:    taker,
		satPerVb: dexaccount.DefaultSatPerVbyte(),
	}
	// Assign through the interface only when non-nil to avoid a typed-nil interface that
	// would defeat the nil guards in the fetch/share helpers.
	if cex != nil {
		w.cex = cex
	}
	if btc != nil {
		w.btc = btc
	}
	if resolver != nil {
		w.resolver = resolver
	}
	return w
}

// SetLND wires the live LND client used for on-chain/LN relay. Safe to call after wallet init.
func (w *Worker) SetLND(client dexaccount.LNDRelay) {
	w.lnd = client
}

// SetLiquidityExecutor wires the trade-scoped outbound reservation and optional
// submarine swap used after a CEX withdrawal arrives and before an offer is taken.
func (w *Worker) SetLiquidityExecutor(executor relayLiquidity) { w.liquidity = executor }

// RunPeriodic polls initiated and arrived buy transactions on interval until ctx is cancelled.
func (w *Worker) RunPeriodic(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		w.runOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) runOnce(ctx context.Context) {
	statuses := []db.TransactionStatus{
		db.StatusCexCryptoWithdrawalInitiated,
		db.StatusCexCryptoWithdrawalArrived,
	}
	txs, err := w.repo.GetTransactionsByStatuses(statuses, "bid")
	if err != nil {
		log.Printf("dexrelay: list transactions: %v", err)
		return
	}
	for i := range txs {
		tx := &txs[i]
		if db.IsDurableRoboSats(tx) {
			continue
		}
		if err := w.process(ctx, tx); err != nil {
			log.Printf("dexrelay: tx %d (%s): %v", tx.ID, tx.Status, err)
		}
	}
}

func (w *Worker) process(ctx context.Context, tx *db.Transaction) error {
	return db.WithLockedTrade(ctx, w.repo, tx, func(fresh *db.Transaction) error {
		if fresh.TransactionComplete || db.IsDurableRoboSats(fresh) {
			return nil
		}
		return w.processLocked(ctx, fresh)
	})
}

func (w *Worker) processLocked(ctx context.Context, tx *db.Transaction) error {
	if db.BisqManaged(tx) {
		return nil
	}
	switch tx.Status {
	case db.StatusCexCryptoWithdrawalInitiated:
		return w.confirmWithdrawal(ctx, tx)
	case db.StatusCexCryptoWithdrawalArrived:
		return w.relayToDEX(ctx, tx)
	default:
		return nil
	}
}

// ProcessRoboSats is invoked only by the durable execution owner under its
// cross-process lock. The periodic relay skips these transactions.
func (w *Worker) ProcessRoboSats(ctx context.Context, tx *db.Transaction) error {
	if !db.IsDurableRoboSats(tx) {
		return fmt.Errorf("durable RoboSats transaction required")
	}
	return w.processLocked(ctx, tx)
}

// confirmWithdrawal advances Initiated → Arrived once the required BTC have landed at
// the address the route watches: the LND hub (hub/swap) or the bisq wallet (direct).
func (w *Worker) confirmWithdrawal(ctx context.Context, tx *db.Transaction) error {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	if meta.ResolvedRoute == nil || !meta.ResolvedRoute.ValidForExecution() {
		return fmt.Errorf("transaction has no valid resolved_route")
	}

	wd := meta.CexWithdrawal
	if wd == nil || wd.WithdrawalID == "" || w.cex == nil || w.btc == nil {
		return fmt.Errorf("withdrawal receipt and proof sources required")
	}
	address := strings.TrimSpace(tx.DestinationAddress)
	if meta.ResolvedRoute.UsesHub() {
		address = strings.TrimSpace(tx.HubAddress)
		if address == "" {
			address = strings.TrimSpace(meta.LNDReceiveAddress)
		}
		if meta.LNDReceiveAddress != "" && address != meta.LNDReceiveAddress {
			return fmt.Errorf("inconsistent hub withdrawal address")
		}
	}
	var snapshot struct {
		Binding *cexaccount.SpotBinding `json:"spot_binding"`
	}
	if len(meta.TradeflowOrder) > 0 {
		if err := json.Unmarshal(meta.TradeflowOrder, &snapshot); err != nil {
			return fmt.Errorf("invalid withdrawal order snapshot: %w", err)
		}
	}
	ctx = cexaccount.WithRecordedSpot(ctx, snapshot.Binding)
	status, err := w.cex.GetWithdrawalStatus(ctx, wd.Provider, wd.WithdrawalID, wd.ClientRequestID)
	if err != nil {
		return err
	}
	proof, err := cexaccount.VerifyWithdrawal(ctx, w.btc, status, wd.Provider, wd.WithdrawalID, wd.TxHash, address, tx.CexBitcoinAmount)
	if errors.Is(err, cexaccount.ErrWithdrawalFailed) {
		tx.SetStatus(db.StatusCexTradeflowNeedsReview, err.Error())
		if saveErr := w.repo.UpdateTransaction(tx); saveErr != nil {
			return fmt.Errorf("%v; persist CexTradeflowNeedsReview: %w", err, saveErr)
		}
		w.notifyReview(tx, "CEX withdrawal failed — manual review required", err.Error())
		return err
	}
	if err != nil || proof == nil {
		return err
	}
	wd.TxHash = proof.TxID
	wd.Confirmations = int(proof.Confirmations)
	tx.CexWithdrawalFee = status.FeeBTC
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	tx.DexOfferCreation = raw
	// A fee deducted from the withdrawal may leave the wallet short. Never
	// spend unrelated hub funds to make up the difference.
	required := math.Max(meta.ResolvedRoute.BTCAmount, meta.ResolvedRoute.RequiredBTCLiquidity)
	if int64(proof.AmountSats) < dexaccount.BTCToSats(required) {
		reason := fmt.Sprintf("withdrawal delivered %d sats, need %d sats before taking the offer", proof.AmountSats, dexaccount.BTCToSats(required))
		tx.SetStatus(db.StatusCexTradeflowNeedsReview, reason)
		if saveErr := w.repo.UpdateTransaction(tx); saveErr != nil {
			return saveErr
		}
		w.notifyReview(tx, "CEX withdrawal arrived short — manual review required", reason)
		return nil
	}
	tx.SetStatus(db.StatusCexCryptoWithdrawalArrived, "")
	return w.repo.UpdateTransaction(tx)
}

// relayToDEX takes the offer and, per route, forwards the BTC to the DEX: on-chain to
// the per-trade destination (hub), over Lightning to the hold invoice (swap), or not at
// all (direct — the bisq wallet already holds the funds and funds the trade itself).
func (w *Worker) relayToDEX(ctx context.Context, tx *db.Transaction) error {
	if db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) {
		return nil
	}
	if w.taker == nil {
		return fmt.Errorf("DEX taker is not configured")
	}

	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}

	exchange := deriveExchange(tx, meta)
	if meta.ResolvedRoute == nil || !meta.ResolvedRoute.ValidForExecution() {
		return fmt.Errorf("transaction has no valid resolved_route")
	}
	easy := db.DexPlatformFromSlug(exchange) == db.DexBisq2
	if easy != (tx.Dex == db.DexBisq2) {
		return fmt.Errorf("bisq2: inconsistent venue identity")
	}
	delivering := easy && tx.Status == db.StatusDexFiatHasArrived
	if easy && meta.ResolvedRoute.IsDirect() {
		return fmt.Errorf("bisq2: invalid direct wallet route")
	}
	if delivering {
		if meta.ContractID() == "" || meta.Execution["bisq2_fiat_confirmed"] != meta.ContractID() || meta.Execution["trade_id"] != meta.ContractID() {
			return fmt.Errorf("bisq2: fiat confirmation is missing")
		}
		if (meta.Execution["bitcoin_payment_method"] == bisq2.BitcoinRailLN) != meta.ResolvedRoute.UsesLightning() || tx.DexOfferID == "" || meta.OfferID() != tx.DexOfferID || intField(meta.Execution, "requested_sats") != dexaccount.BTCToSats(meta.ResolvedRoute.BTCAmount) {
			return fmt.Errorf("bisq2: take receipt differs from the accepted offer")
		}
		if _, err := db.ValidateFiatArrivalEvidence(tx); err != nil {
			return err
		}
	}
	offerID := meta.OfferID()
	if offerID == "" {
		offerID = strings.TrimSpace(stringFromSelectedOffer(meta.SelectedOffer, "offer_id"))
	}
	if offerID == "" {
		return fmt.Errorf("no offer_id in DexOfferCreation")
	}
	if strings.TrimSpace(tx.DexOfferID) == "" {
		tx.DexOfferID = offerID
	}

	// A recorded intent means a previous run reached the broadcast step: the
	// send and the finishRelay persist are not atomic, so a DB failure or a
	// crash between them would otherwise double-send on retry. Reconcile
	// against LND history here — before Take (which re-runs and overwrites
	// Execution on some routes) — and never auto-resend.
	if _, recorded := meta.Execution[relayIntentKey]; recorded {
		if easy && !delivering {
			return w.parkTakenFundingReview(tx, fmt.Errorf("bisq2: unexpected payment intent before fiat confirmation"))
		}
		intent, ok := relayIntentFromExecution(meta.Execution)
		if !ok {
			return w.parkTakenFundingReview(tx, fmt.Errorf("invalid recorded relay intent; refusing to auto-resend"))
		}
		paymentSat, _ := relayLightningBudget(tx, meta)
		return w.reconcileRelayIntent(ctx, tx, meta, exchange, db.CexToDexRelayDetails{
			AmountSat:   paymentSat,
			SatPerVbyte: w.satPerVb,
			SentAt:      time.Now().UTC(),
		}, intent)
	}

	paymentSat, routingFeeSat := relayLightningBudget(tx, meta)
	prepared := false
	var roboPreparation interface {
		RoboSatsLiquidityPrepared(context.Context, uint64, bool) (bool, error)
	}
	if db.IsDurableRoboSats(tx) {
		var ok bool
		roboPreparation, ok = w.taker.(interface {
			RoboSatsLiquidityPrepared(context.Context, uint64, bool) (bool, error)
		})
		if !ok {
			return fmt.Errorf("RoboSats durable liquidity preparation unavailable")
		}
		prepared, err = roboPreparation.RoboSatsLiquidityPrepared(ctx, uint64(tx.ID), false)
		if err != nil {
			return err
		}
	}
	reservationID := fmt.Sprintf("relay-trade-%d", tx.ID)
	if meta.ResolvedRoute.UsesLightning() && !prepared && (!easy || delivering) {
		if w.liquidity == nil {
			return fmt.Errorf("lightning liquidity preparation is not configured")
		}
		if err := w.liquidity.PrepareOutbound(ctx, reservationID, tx.ID, paymentSat, routingFeeSat); err != nil {
			if !liquiditySettlementPending(err) && moneyMayHaveMoved(err) {
				tx.SetStatus(db.StatusLiquidityPreparationNeedsReview, err.Error())
				if persistErr := w.repo.UpdateTransaction(tx); persistErr != nil {
					return fmt.Errorf("prepare RoboSats outbound liquidity: %v; persist review status: %w", err, persistErr)
				}
				w.notifyReview(tx, "Liquidity preparation parked for manual review", err.Error())
			}
			return fmt.Errorf("prepare RoboSats outbound liquidity: %w", err)
		}
		if roboPreparation != nil {
			if _, err := roboPreparation.RoboSatsLiquidityPrepared(ctx, uint64(tx.ID), true); err != nil {
				_ = w.liquidity.Release(context.WithoutCancel(ctx), reservationID)
				return err
			}
			prepared = true
		} else {
			defer func() { _ = w.liquidity.Release(context.WithoutCancel(ctx), reservationID) }()
		}
	}
	if roboPreparation != nil && meta.ResolvedRoute.UsesLightning() && w.liquidity != nil {
		// Keep the outbound liquidity reservation intact across 45s RoboSats
		// funding passes so another worker/swap cannot spend those sats before
		// bond/escrow HTLCs are submitted; release it once funding finishes.
		defer func() {
			if db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) {
				_ = w.liquidity.Release(context.WithoutCancel(ctx), reservationID)
			}
		}()
	}

	// RoboSats and Mostro reconcile through their durable sessions. A plain
	// take has no safe automatic retry after the request may have left us.
	if meta.TakeIntent != nil {
		return w.parkTakenFundingReview(tx, fmt.Errorf("take outcome unknown for %s offer %s; verify the venue before funding", meta.TakeIntent.Exchange, meta.TakeIntent.Reference))
	}
	if strings.EqualFold(exchange, "mostro") && meta.Execution != nil && meta.Execution["mostro_session_id"] == nil {
		return w.parkTakenFundingReview(tx, fmt.Errorf("mostro: legacy execution needs manual recovery"))
	}
	resumingContract := meta.Execution != nil && (strings.EqualFold(exchange, "peachbitcoin") || strings.EqualFold(exchange, "hodlhodl"))
	if meta.Execution == nil || strings.EqualFold(exchange, "mostro") || (strings.EqualFold(exchange, "robosats") && meta.Execution["robosats_funded"] != true) {
		if easy || strings.EqualFold(exchange, "hodlhodl") || strings.EqualFold(exchange, "bisq") || strings.EqualFold(exchange, "peachbitcoin") {
			meta.TakeIntent = &db.VenueIntent{Exchange: exchange, Reference: offerID, StartedAt: time.Now().UTC()}
			raw, err := db.MarshalDexOfferCreation(meta)
			if err != nil {
				return err
			}
			tx.DexOfferCreation = raw
			if err := w.repo.UpdateTransaction(tx); err != nil {
				return fmt.Errorf("persist take intent: %w", err)
			}
		}
		takeResult, takeErr := w.taker.Take(ctx, dexaccount.OfferInput{
			Settlement:      meta.ResolvedRoute.Settlement,
			Exchange:        exchange,
			OfferID:         offerID,
			FiatAmount:      takeFiatAmount(tx, meta),
			BTCAmount:       takeBTCAmount(tx, meta, paymentSat),
			RequestID:       uint64(tx.ID),
			VenueNodePubKey: strings.TrimSpace(stringFromSelectedOffer(meta.SelectedOffer, "venue_node_pubkey")),
			CoordinatorID:   strings.TrimSpace(stringFromSelectedOffer(meta.SelectedOffer, "venue_coordinator_id")),
			QuoteID:         strings.TrimSpace(stringFromSelectedOffer(meta.SelectedOffer, "quote_id")),
			ProtocolVersion: intFromSelectedOffer(meta.SelectedOffer, "protocol_version", 0),
			SourceEventID:   strings.TrimSpace(stringFromSelectedOffer(meta.SelectedOffer, "source_event_id")),
			FiatCurrency:    tx.FiatCurrency, PaymentMethod: tx.PaymentMethod,
			MaxPaymentSat:      maxSatFromSelectedOffer(meta.SelectedOffer, "max_escrow_sat", paymentSat-int64(math.Round(meta.ResolvedRoute.SecurityDepositBTC*1e8))),
			MaxBondSat:         maxSatFromSelectedOffer(meta.SelectedOffer, "max_bond_sat", int64(math.Round(meta.ResolvedRoute.SecurityDepositBTC*1e8))),
			RoutingFeeSat:      routingFeeSat,
			PaymentAccountID:   takePaymentAccountID(meta),
			MaxWalletDebitSats: takeMaxWalletDebit(meta),
			MinVolumeAsLong:    takeMinVolume(meta),
		})
		if takeErr == nil && (takeResult == nil || len(takeResult.Execution) == 0) {
			takeErr = fmt.Errorf("venue returned no take receipt")
		}
		if takeErr != nil {
			if meta.TakeIntent != nil {
				return w.parkTakenFundingReview(tx, fmt.Errorf("verify %s offer %s before funding, take outcome uncertain: %w", exchange, offerID, takeErr))
			}
			return fmt.Errorf("take offer: %w", takeErr)
		}
		meta.TakeIntent = nil
		meta.Execution = takeResult.Execution
		if takeResult.DepositAddress != "" {
			meta.Execution["deposit_address"] = takeResult.DepositAddress
		}
		if takeResult.LNInvoice != "" {
			meta.Execution["invoice"] = takeResult.LNInvoice
		}
		if meta.BisqExecution != nil {
			meta.BisqExecution.Stage = db.BisqStageTaken
		}
		applyTakenFiatAmount(tx, takeResult.Execution)
		raw, marshalErr := db.MarshalDexOfferCreation(meta)
		if marshalErr != nil {
			return marshalErr
		}
		tx.DexOfferCreation = raw
		if err := w.repo.UpdateTransaction(tx); err != nil {
			return err
		}
	}

	// Easy sends directly to the buyer. Exchange payment data now and wait
	// for the fiat worker to verify and confirm the credit before delivery.
	if easy && !delivering {
		if meta.ContractID() == "" {
			return w.parkTakenFundingReview(tx, fmt.Errorf("bisq2: missing trade ID"))
		}
		tx.DexOfferTaken = time.Now().UTC()
		tx.SetStatus(db.StatusDexPositionTaken, "")
		if err := w.repo.UpdateTransaction(tx); err != nil {
			return err
		}
		if w.OnTaken != nil {
			w.OnTaken(ctx, tx.ID)
		}
		return nil
	}
	// Structured venues (Bisq) expose the counterparty's fiat details in the trade contract
	// the moment the offer is taken, so capture them here before any BTC moves. Chat venues
	// (Robosats) are handled by the healthcheck instead — their details arrive over a
	// conversation. Best-effort: a miss is logged, never fatal to the BTC relay.
	w.populateCounterpartyPayment(ctx, tx, meta, exchange)

	relayDetails := db.CexToDexRelayDetails{
		AmountSat:   paymentSat,
		SatPerVbyte: w.satPerVb,
		SentAt:      time.Now().UTC(),
	}

	if strings.EqualFold(exchange, "mostro") {
		// Take has reconciled the durable escrow and authenticated daemon acceptance.
		relayDetails.PaymentMethod = "lightning"
		relayDetails.PaymentHash = dexaccount.StringField(meta.Execution, "payment_hash")
		if v, ok := meta.Execution["amount_sat"].(int64); ok {
			relayDetails.AmountSat = v
		}
		return w.finishRelay(ctx, tx, meta, relayDetails)
	}
	if strings.EqualFold(exchange, "robosats") && meta.Execution != nil && meta.Execution["robosats_funded"] == true {
		relayDetails.PaymentMethod = "lightning"
		relayDetails.PaymentHash = dexaccount.StringField(meta.Execution, "payment_hash")
		if v, ok := meta.Execution["amount_sat"].(int64); ok {
			relayDetails.AmountSat = v
		}
		return w.finishRelay(ctx, tx, meta, relayDetails)
	}

	// Direct route (bisq v1): the funds are already in our bisq wallet; the daemon funds
	// the multisig from there. Nothing to send on-chain — just record the taken offer.
	if meta.ResolvedRoute.IsDirect() {
		relayDetails.DepositAddress = strings.TrimSpace(tx.DestinationAddress)
		relayDetails.PaymentMethod = "direct"
		return w.finishRelay(ctx, tx, meta, relayDetails)
	}

	// Hub/Swap: we must forward from the LND hub. Resolve the per-trade target.
	if w.lnd == nil {
		return w.parkTakenFundingReview(tx, fmt.Errorf("LND client is not configured"))
	}
	depositAddr := meta.EscrowOrDepositAddress()
	invoice := meta.LNInvoice()
	if delivering || resumingContract || (depositAddr == "" && invoice == "") {
		var resolveErr error
		depositAddr, invoice, resolveErr = w.taker.ResolveDeposit(ctx, exchange, meta.Execution)
		if resolveErr != nil {
			// Pending escrow provisioning (e.g. HodlHodl waiting for a human
			// maker's payment password) is retryable across periodic sweeps
			// without holding the global execution lock or parking the trade.
			if errors.Is(resolveErr, dexaccount.ErrDepositPending) {
				return resolveErr
			}
			return w.parkTakenFundingReview(tx, resolveErr)
		}
		if depositAddr != "" {
			meta.Execution["deposit_address"] = depositAddr
		}
		if invoice != "" {
			meta.Execution["invoice"] = invoice
		}
	}
	if strings.EqualFold(exchange, "hodlhodl") {
		relayDetails.AmountSat, err = dexaccount.HodlFundingSats(meta.Execution, relayDetails.AmountSat)
		if err != nil {
			return w.parkTakenFundingReview(tx, err)
		}
	}
	if strings.EqualFold(exchange, "peachbitcoin") {
		if sats, ok := int64FromAny(meta.Execution["amount_sat"]); !ok || sats != relayDetails.AmountSat {
			return w.parkTakenFundingReview(tx, fmt.Errorf("peach: contract volume mismatch"))
		}
		applyTakenFiatAmount(tx, meta.Execution)
	}
	if delivering {
		method := meta.Execution["bitcoin_payment_method"]
		if !(method == bisq2.BitcoinRailMainChain && depositAddr != "" && invoice == "") &&
			!(method == bisq2.BitcoinRailLN && invoice != "" && depositAddr == "") {
			return w.parkTakenFundingReview(tx, fmt.Errorf("bisq2: payment data differs from the agreed Bitcoin method"))
		}
	}
	if relayDetails.AmountSat <= 0 {
		return w.parkTakenFundingReview(tx, fmt.Errorf("invalid relay amount"))
	}

	// Decode and validate the LN invoice before the intent is recorded so the
	// payment hash is part of the durable pre-broadcast intent. Like the
	// broadcast below, an on-chain deposit address takes precedence over an
	// invoice when both are present.
	var decoded *lnd.DecodedInvoice
	if depositAddr == "" && invoice != "" {
		decoder, ok := w.lnd.(invoiceDecoder)
		if !ok {
			return w.parkTakenFundingReview(tx, fmt.Errorf("LND invoice decoder is not configured"))
		}
		var decodeErr error
		decoded, decodeErr = decoder.DecodeInvoice(ctx, invoice)
		if decodeErr != nil {
			return w.parkTakenFundingReview(tx, fmt.Errorf("decode RoboSats invoice: %w", decodeErr))
		}
		if easy && (decoded == nil || decoded.NumSatoshis != strconv.FormatInt(relayDetails.AmountSat, 10) || routingFeeSat <= 0) {
			return w.parkTakenFundingReview(tx, fmt.Errorf("bisq2: invoice amount or routing fee budget is invalid"))
		}
		if validationErr := validateInvoice(invoice, decoded, relayDetails.AmountSat, time.Now()); validationErr != nil {
			return w.parkTakenFundingReview(tx, validationErr)
		}
	}
	if depositAddr == "" && invoice == "" {
		return w.parkTakenFundingReview(tx, fmt.Errorf("no deposit address or invoice available for relay"))
	}
	if depositAddr != "" {
		feeRate, feeErr := w.resolveOnChainFeeRate(ctx)
		if feeErr != nil {
			return w.parkTakenFundingReview(tx, feeErr)
		}
		relayDetails.SatPerVbyte = feeRate
	}

	// Persist the exact signed transaction identity before publishing.
	switch {
	case depositAddr != "":
		sender, ok := w.lnd.(lnd.TradeFunder)
		if !ok {
			return w.parkTakenFundingReview(tx, fmt.Errorf("fee-capped wallet funding unavailable"))
		}
		label := "dexrelay-" + rand.Text()
		prepared, sendErr := lnd.FundTrade(ctx, sender, depositAddr, relayDetails.AmountSat, meta.ResolvedRoute.HubFundingFeeSats(), relayDetails.SatPerVbyte, label, func(p lnd.PreparedFunding) error {
			relayDetails.TxID = p.TxID
			relayDetails.FeeSat = int64(p.FeeSats)
			return w.persistRelayIntent(tx, &meta, depositAddr, "", "", relayDetails, label)
		})
		if sendErr != nil {
			if _, recorded := meta.Execution[relayIntentKey]; recorded && !db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) {
				return fmt.Errorf("LND on-chain intent: %w", sendErr)
			}
			return w.parkTakenFundingReview(tx, fmt.Errorf("LND send on-chain: %w", sendErr))
		}
		relayDetails.DepositAddress = depositAddr
		relayDetails.PaymentMethod = "onchain"
		tx.DestinationAddress = depositAddr
		return w.completeRelayWithProof(ctx, tx, meta, exchange, relayDetails, prepared.TxID)
	case invoice != "":
		if err := w.persistRelayIntent(tx, &meta, "", invoice, decoded.PaymentHash, relayDetails, ""); err != nil {
			return err
		}
		_, payErr := w.lnd.PayInvoice(ctx, invoice, routingFeeSat)
		if payErr != nil {
			return w.parkTakenFundingReview(tx, fmt.Errorf("LND pay invoice: %w", payErr))
		}
		relayDetails.PaymentHash = decoded.PaymentHash
		relayDetails.Invoice = invoice
		relayDetails.PaymentMethod = "lightning"
		return w.completeRelayWithProof(ctx, tx, meta, exchange, relayDetails, decoded.PaymentHash)
	default:
		return w.parkTakenFundingReview(tx, fmt.Errorf("no deposit address or invoice available for relay"))
	}
}

func relayLightningBudget(tx *db.Transaction, meta db.DexOfferMeta) (paymentSat, routingFeeSat int64) {
	routingFeeSat = 100
	amountBTC := tx.CexBitcoinAmount
	if meta.ResolvedRoute != nil && meta.ResolvedRoute.RequiredBTCLiquidity > 0 {
		amountBTC = meta.ResolvedRoute.RequiredBTCLiquidity
	}
	if len(meta.TradeflowOrder) > 0 {
		var snapshot struct {
			RequiredBTCLiquidity   float64
			RoutingFeeAllowanceSat int64
		}
		if json.Unmarshal(meta.TradeflowOrder, &snapshot) == nil {
			if snapshot.RequiredBTCLiquidity > 0 {
				amountBTC = snapshot.RequiredBTCLiquidity
			}
			if snapshot.RoutingFeeAllowanceSat > 0 {
				routingFeeSat = snapshot.RoutingFeeAllowanceSat
			}
		}
	}
	// A withdrawal reserve or a lower actual network fee must never
	// increase the principal sent to a HodlHodl or Peach contract.
	if meta.ResolvedRoute != nil && (strings.EqualFold(meta.Exchange(), "hodlhodl") || strings.EqualFold(meta.Exchange(), "peachbitcoin") || tx.Dex == db.DexBisq2) {
		amountBTC = meta.ResolvedRoute.BTCAmount
	}
	if tx.Dex == db.DexBisq2 && meta.ResolvedRoute != nil {
		routingFeeSat = meta.ResolvedRoute.RoutingFeeAllowanceSat
	}
	return dexaccount.BTCToSats(amountBTC), routingFeeSat
}

func takeBTCAmount(tx *db.Transaction, meta db.DexOfferMeta, paymentSat int64) float64 {
	if meta.BisqExecution != nil && meta.BisqExecution.TradeAmountSats > 0 {
		return dexaccount.SatsToBTC(int64(meta.BisqExecution.TradeAmountSats))
	}
	return float64(paymentSat) / 1e8
}

func takeFiatAmount(tx *db.Transaction, meta db.DexOfferMeta) float64 {
	if meta.BisqExecution != nil && meta.BisqExecution.FiatAmount > 0 {
		return meta.BisqExecution.FiatAmount
	}
	return tx.FiatAmount
}

func takePaymentAccountID(meta db.DexOfferMeta) string {
	if meta.BisqExecution == nil {
		return ""
	}
	return meta.BisqExecution.PaymentAccountID
}

func takeMaxWalletDebit(meta db.DexOfferMeta) uint64 {
	if meta.BisqExecution == nil {
		return 0
	}
	return meta.BisqExecution.MaxWalletDebitSats
}

func takeMinVolume(meta db.DexOfferMeta) int64 {
	if meta.BisqExecution == nil {
		return 0
	}
	return meta.BisqExecution.MinVolumeAsLong
}

func applyTakenFiatAmount(tx *db.Transaction, execution map[string]any) {
	if tx == nil || execution == nil {
		return
	}
	switch v := execution["fiat_amount"].(type) {
	case float64:
		if v > 0 {
			tx.FiatAmount = v
		}
	}
}

func validateInvoice(invoice string, decoded *lnd.DecodedInvoice, prepared int64, now time.Time) error {
	if decoded == nil {
		return fmt.Errorf("invoice decode returned no data")
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(invoice)), "lnbc") {
		return fmt.Errorf("invoice network is not Bitcoin mainnet")
	}
	amount, err := strconv.ParseInt(decoded.NumSatoshis, 10, 64)
	if err != nil || amount <= 0 {
		return fmt.Errorf("invoice amount is invalid")
	}
	if amount > prepared {
		return fmt.Errorf("invoice amount %d sats exceeds prepared balance %d sats", amount, prepared)
	}
	ts, err := strconv.ParseInt(decoded.Timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("invoice timestamp is invalid")
	}
	expiry, err := strconv.ParseInt(decoded.Expiry, 10, 64)
	if err != nil || expiry <= 0 {
		return fmt.Errorf("invoice expiry is invalid")
	}
	if !time.Unix(ts, 0).Add(time.Duration(expiry) * time.Second).After(now) {
		return fmt.Errorf("invoice is expired")
	}
	if strings.TrimSpace(decoded.Destination) == "" || strings.TrimSpace(decoded.PaymentHash) == "" {
		return fmt.Errorf("invoice destination or payment hash is missing")
	}
	return nil
}

// populateCounterpartyPayment fetches a structured venue's counterparty fiat details once and
// stores them on the row's counterparty_payment_info column. Chat venues are skipped (the
// healthcheck drives their conversation). Best-effort: failures (e.g. contract not ready yet)
// are logged, not fatal, so they never block the BTC relay.
func (w *Worker) populateCounterpartyPayment(ctx context.Context, tx *db.Transaction, meta db.DexOfferMeta, exchange string) {
	if w.resolver == nil || meta.Execution == nil || len(tx.CounterpartyPaymentInfo) > 0 {
		return
	}
	if !w.resolver.IsStructuredVenue(exchange) {
		return
	}
	if info, err := w.resolver.FetchCounterparty(ctx, exchange, meta.Execution); err != nil {
		log.Printf("dexrelay: tx %d fetch counterparty payment (%s): %v", tx.ID, exchange, err)
		return
	} else if len(info) == 0 {
		return
	} else {
		tx.CounterpartyPaymentInfo = info
	}
	if err := w.repo.UpdateTransaction(tx); err != nil {
		log.Printf("dexrelay: tx %d persist counterparty payment (%s): %v", tx.ID, exchange, err)
	}
}

func (w *Worker) parkTakenFundingReview(tx *db.Transaction, cause error) error {
	if tx == nil {
		return cause
	}
	tx.SetStatus(db.StatusDexTakenFundingNeedsReview, cause.Error())
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return fmt.Errorf("%v; persist DexTakenFundingNeedsReview: %w", cause, err)
	}
	w.notifyReview(tx, "DEX funding parked for manual review", cause.Error())
	return cause
}

// finishRelay persists the relay outcome and advances the row to DexPositionTaken.
func (w *Worker) finishRelay(ctx context.Context, tx *db.Transaction, meta db.DexOfferMeta, relayDetails db.CexToDexRelayDetails) error {
	relayJSON, err := json.Marshal(relayDetails)
	if err != nil {
		return err
	}
	metaRaw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}

	tx.CexToDexWithdrawalTxDetails = relayJSON
	tx.DexOfferCreation = metaRaw
	if tx.Dex == db.DexBisq2 && tx.Status == db.StatusDexFiatHasArrived {
		// The release worker owns the final state transition after delivery.
		return w.repo.UpdateTransaction(tx)
	}
	tx.SetStatus(db.StatusDexPositionTaken, "")
	tx.DexOfferTaken = time.Now().UTC()
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return err
	}
	if w.OnTaken != nil {
		w.OnTaken(ctx, tx.ID)
	}
	return nil
}

// relayIntentKey is the DexOfferCreation execution field holding the durable
// pre-broadcast payment intent. Its presence means a previous run got as far
// as the broadcast step, so a resume must reconcile — never auto-resend.
const relayIntentKey = "relay_intent"

// relayIntent is the durable pre-broadcast record of one LND relay: what the
// worker is about to send, persisted before SendOnChain/PayInvoice runs.
type relayIntent struct {
	TxID        string
	FeeSat      int64
	Label       string
	Method      string
	Address     string
	Invoice     string
	PaymentHash string
	AmountSat   int64
	SatPerVbyte int64
}

// relayIntentFromExecution reads the recorded intent, if any. It tolerates the
// JSON round-trip (numbers decode as float64) and rejects malformed intents.
func relayIntentFromExecution(execution map[string]any) (*relayIntent, bool) {
	if execution == nil {
		return nil, false
	}
	raw, ok := execution[relayIntentKey].(map[string]any)
	if !ok || raw == nil {
		return nil, false
	}
	intent := &relayIntent{
		Label:       dexaccount.StringField(raw, "label"),
		Method:      dexaccount.StringField(raw, "method"),
		Address:     dexaccount.StringField(raw, "address"),
		Invoice:     dexaccount.StringField(raw, "invoice"),
		PaymentHash: dexaccount.StringField(raw, "payment_hash"),
		TxID:        dexaccount.StringField(raw, "txid"),
		FeeSat:      intField(raw, "fee_sat"),
		AmountSat:   intField(raw, "amount_sat"),
		SatPerVbyte: intField(raw, "sat_per_vbyte"),
	}
	if intent.AmountSat <= 0 {
		return nil, false
	}
	switch intent.Method {
	case "onchain":
		if intent.Address == "" || intent.Label == "" {
			return nil, false
		}
	case "lightning":
		if intent.PaymentHash == "" {
			return nil, false
		}
	default:
		return nil, false
	}
	return intent, true
}

func intField(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// persistRelayIntent records what the worker is about to broadcast and returns
// nil only once that intent is durable. Callers must not broadcast on error.
func (w *Worker) persistRelayIntent(tx *db.Transaction, meta *db.DexOfferMeta, depositAddr, invoice, paymentHash string, relayDetails db.CexToDexRelayDetails, label string) error {
	if meta.Execution == nil {
		meta.Execution = map[string]any{}
	}
	intent := map[string]any{
		"amount_sat":    relayDetails.AmountSat,
		"created_at":    time.Now().UTC().Format(time.RFC3339Nano),
		"sat_per_vbyte": relayDetails.SatPerVbyte,
	}
	if depositAddr != "" {
		intent["method"] = "onchain"
		intent["label"] = label
		intent["txid"] = relayDetails.TxID
		intent["fee_sat"] = relayDetails.FeeSat
		intent["address"] = depositAddr
	} else {
		intent["method"] = "lightning"
		intent["invoice"] = invoice
		intent["payment_hash"] = paymentHash
	}
	meta.Execution[relayIntentKey] = intent
	raw, err := db.MarshalDexOfferCreation(*meta)
	if err != nil {
		delete(meta.Execution, relayIntentKey)
		return err
	}
	tx.DexOfferCreation = raw
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return fmt.Errorf("persist relay intent: %w", err)
	}
	return nil
}

// reconcileRelayIntent resumes a run that recorded an intent but never
// finished. It never broadcasts: a send proven by LND history completes the
// relay, anything else parks for manual review.
func (w *Worker) reconcileRelayIntent(ctx context.Context, tx *db.Transaction, meta db.DexOfferMeta, exchange string, relayDetails db.CexToDexRelayDetails, intent *relayIntent) error {
	switch intent.Method {
	case "onchain":
		finder, ok := w.lnd.(onchainSendFinder)
		if !ok {
			return w.parkTakenFundingReview(tx, fmt.Errorf("relay intent already recorded for %s; LND history lookup unavailable, refusing to auto-resend", intent.Address))
		}
		txid, found, err := finder.FindLabeledSend(ctx, intent.Address, intent.AmountSat, intent.Label)
		if err != nil {
			return w.parkTakenFundingReview(tx, fmt.Errorf("reconcile relay intent for %s: %v; refusing to auto-resend", intent.Address, err))
		}
		if !found || strings.TrimSpace(txid) == "" {
			return w.parkTakenFundingReview(tx, fmt.Errorf("relay intent already recorded for %s (%d sats) with no matching LND send; refusing to auto-resend", intent.Address, intent.AmountSat))
		}
		if intent.TxID != "" && intent.TxID != txid {
			return w.parkTakenFundingReview(tx, fmt.Errorf("wallet transaction differs from prepared relay"))
		}
		relayDetails.TxID = txid
		relayDetails.FeeSat = intent.FeeSat
		relayDetails.DepositAddress = intent.Address
		relayDetails.AmountSat = intent.AmountSat
		relayDetails.PaymentMethod = "onchain"
		tx.DestinationAddress = intent.Address
		return w.completeRelayWithProof(ctx, tx, meta, exchange, relayDetails, txid)
	case "lightning":
		querier, ok := w.lnd.(lightningPaymentQuerier)
		if !ok {
			return w.parkTakenFundingReview(tx, fmt.Errorf("relay intent already recorded for payment %s; LND history lookup unavailable, refusing to auto-resend", intent.PaymentHash))
		}
		status, found, err := querier.LookupLightningPayment(ctx, intent.PaymentHash)
		if err != nil {
			return w.parkTakenFundingReview(tx, fmt.Errorf("reconcile relay intent for payment %s: %v; refusing to auto-resend", intent.PaymentHash, err))
		}
		if !found || !strings.EqualFold(strings.TrimSpace(status), "SUCCEEDED") {
			reason := fmt.Sprintf("no succeeded LND payment for recorded relay intent (payment %s)", intent.PaymentHash)
			if found {
				reason = fmt.Sprintf("recorded relay payment %s is %s", intent.PaymentHash, strings.TrimSpace(status))
			}
			return w.parkTakenFundingReview(tx, fmt.Errorf("%s; refusing to auto-resend", reason))
		}
		relayDetails.PaymentHash = intent.PaymentHash
		relayDetails.Invoice = intent.Invoice
		relayDetails.AmountSat = intent.AmountSat
		relayDetails.PaymentMethod = "lightning"
		return w.completeRelayWithProof(ctx, tx, meta, exchange, relayDetails, intent.PaymentHash)
	default:
		return w.parkTakenFundingReview(tx, fmt.Errorf("unknown relay intent method %q; refusing to auto-resend", intent.Method))
	}
}

// completeRelayWithProof reports the venue notification and then persists the
// relay outcome. Both steps run after funds moved, so any failure parks with
// the broadcast receipt attached instead of dropping the txid/payment hash.
func (w *Worker) completeRelayWithProof(ctx context.Context, tx *db.Transaction, meta db.DexOfferMeta, exchange string, relayDetails db.CexToDexRelayDetails, proof string) error {
	if err := reportVenueBtcSent(ctx, w.taker, exchange, meta.Execution, proof); err != nil {
		return w.parkBroadcastWithReceipt(tx, meta, relayDetails, err)
	}
	if tx.Dex == db.DexBisq2 {
		meta.Execution["bisq2_delivery_proof"] = proof
	}
	if err := w.finishRelay(ctx, tx, meta, relayDetails); err != nil {
		return w.parkBroadcastWithReceipt(tx, meta, relayDetails, fmt.Errorf("persist relay receipt: %w", err))
	}
	return nil
}

// parkBroadcastWithReceipt parks a row whose funds already moved, keeping the
// txid/payment hash on the row so the operator can reconcile the broadcast.
// Like parkTakenFundingReview it returns the cause when the park persists.
func (w *Worker) parkBroadcastWithReceipt(tx *db.Transaction, meta db.DexOfferMeta, relayDetails db.CexToDexRelayDetails, cause error) error {
	if tx == nil {
		return cause
	}
	if relayJSON, err := json.Marshal(relayDetails); err == nil {
		tx.CexToDexWithdrawalTxDetails = relayJSON
	}
	if metaRaw, err := db.MarshalDexOfferCreation(meta); err == nil {
		tx.DexOfferCreation = metaRaw
	}
	reason := cause.Error()
	if proof := relayProof(relayDetails); proof != "" {
		reason = fmt.Sprintf("%s (relay proof: %s)", reason, proof)
	}
	tx.SetStatus(db.StatusDexTakenFundingNeedsReview, reason)
	if err := w.repo.UpdateTransaction(tx); err != nil {
		return fmt.Errorf("%v; persist DexTakenFundingNeedsReview: %w", cause, err)
	}
	w.notifyReview(tx, "DEX broadcast parked with receipt — manual review required", reason)
	return cause
}

func relayProof(relayDetails db.CexToDexRelayDetails) string {
	if txid := strings.TrimSpace(relayDetails.TxID); txid != "" {
		return txid
	}
	return strings.TrimSpace(relayDetails.PaymentHash)
}

// deriveExchange resolves the DEX venue slug from the offer metadata, falling back to
// the transaction's Dex column. The slug carries the bisq vs bisq2 distinction that the
// Dex column ("bisq") does not.
func deriveExchange(tx *db.Transaction, meta db.DexOfferMeta) string {
	if ex := strings.TrimSpace(meta.Exchange()); ex != "" {
		return ex
	}
	if ex := strings.TrimSpace(stringFromSelectedOffer(meta.SelectedOffer, "exchange")); ex != "" {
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

func stringFromSelectedOffer(raw json.RawMessage, field string) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	return dexaccount.StringField(m, field)
}

func intFromSelectedOffer(raw json.RawMessage, field string, fallback int) int {
	var offer map[string]any
	if json.Unmarshal(raw, &offer) != nil {
		return fallback
	}
	switch value := offer[field].(type) {
	case float64:
		if value > 0 {
			return int(value)
		}
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed > 0 {
			return parsed
		}
	}
	return fallback
}

func maxSatFromSelectedOffer(raw json.RawMessage, field string, fallback int64) int64 {
	if fallback < 0 {
		fallback = 0
	}
	var offer map[string]any
	if json.Unmarshal(raw, &offer) != nil {
		return fallback
	}
	switch value := offer[field].(type) {
	case float64:
		if value > 0 {
			return int64(value)
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return fallback
}

func int64FromAny(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(math.Round(x)), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

// DeliverBisqEasy runs under the release worker's execution lock after
// independent fiat verification and a durable daemon confirmation.
func (w *Worker) DeliverBisqEasy(ctx context.Context, tx *db.Transaction) error {
	if tx.Dex != db.DexBisq2 || tx.Status != db.StatusDexFiatHasArrived {
		return fmt.Errorf("bisq2: delivery outside fiat release")
	}
	return w.relayToDEX(ctx, tx)
}
