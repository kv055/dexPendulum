package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"commons/peach"
	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/dexnotify"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/mostro"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

// defaultRecoveryGracePeriod is how long a row must sit in an intermediate tradeflow
// state before the recovery worker acts on it — long enough that a still-running
// synchronous TradeFlow.Run cannot be mistaken for an abandoned row.
const (
	defaultRecoveryGracePeriod     = 3 * time.Minute
	defaultBisqFiatEscalationDelay = 2 * time.Hour
	defaultFiatArrivedAlertAfter   = 30 * time.Minute
	roboSatsOrderCheckTimeout      = 15 * time.Second
)

// TradeflowRecoverer drives stuck/failed tradeflow rows forward. Implemented by
// *tradeflow.TradeFlow; declared here so healthcheck depends only on what it needs.
type TradeflowRecoverer interface {
	// ResumeExchangeTrade continues a trade between its purchase and its transfer.
	ResumeExchangeTrade(ctx context.Context, tx *db.Transaction) error
	// HedgeReturnedBTC opens one new hedge for BTC that a DEX gave back, and stops the
	// trade for the operator. It is called again until the saved hedge is done.
	HedgeReturnedBTC(ctx context.Context, tx *db.Transaction, proof string) error
}

type transactionStore interface {
	db.ExecutionStore
	GetTransactionsForHealthcheck() ([]db.Transaction, error)
	UpdateTransaction(tx *db.Transaction) error
}

type bitcoinTransactionSource interface {
	FetchTransaction(ctx context.Context, txid string) (*bitcoin.TxStatus, error)
}

type bisqPositionSource interface {
	GetPosition(ctx context.Context, tradeID string) (*bisq.Trade, error)
}

type hodlPositionSource interface {
	GetContract(ctx context.Context, contractID string) (*hodlhodl.Contract, error)
	IsContractCompleted(ctx context.Context, contractID string) (bool, error)
}

type peachPositionSource interface {
	GetContract(ctx context.Context, contractID string) (*peach.Contract, error)
}

type peachClientResolver func(ctx context.Context) (*peach.Client, error)

// reviewFlagger records an operator-facing review reason without changing the
// row's status, so the workers that own it keep running.
type reviewFlagger interface {
	FlagTransactionForReview(ctx context.Context, id uint, expected db.TransactionStatus, reason string) (bool, error)
}

// roboSatsOrderSource reads a RoboSats order through the trade's pinned client.
type roboSatsOrderSource interface {
	RoboSatsOrder(ctx context.Context, transactionID uint, ref string) (*robosats.Position, error)
}

type anomalyNotifier interface {
	Enabled() bool
	NotifyAnomaly(ctx context.Context, exchange, tradeID, reason, detail string) error
}

type paymentResolver interface {
	IsStructuredVenue(exchange string) bool
	FetchCounterparty(ctx context.Context, exchange string, execution map[string]any) (json.RawMessage, error)
	CaptureChatPayment(ctx context.Context, req dexaccount.ChatRequest) (json.RawMessage, error)
}

type bisqFiatEscalationState struct {
	firstSeen time.Time
	notifying bool
	notified  bool
}

type anomalyDeliveryState struct {
	notifying bool
	notified  bool
	lastSent  time.Time
}

type fiatArrivedState struct {
	since     time.Time
	notifying bool
	notified  bool
}

// mostroReconciler has no command or payment methods: health checks only observe.
type mostroReconciler interface {
	Reconcile(context.Context, uint64, string) (bool, error)
}

type tradeChatRegistrar interface {
	RegisterTradeChat(context.Context, string, string) error
}

// HealthChecker queries incomplete transactions and verifies their actual state
// against external systems, advancing their status where appropriate.
type HealthChecker struct {
	BisqEasyConfirmed       func(context.Context, string) (bool, error)
	BisqEasyState           func(context.Context, string) (state string, ended bool, err error)
	Wallet                  func() WalletSource // nil while our wallet is not connected
	bisqPayoutConfirmations int
	mostro                  mostroReconciler
	repo                    transactionStore
	btc                     bitcoinTransactionSource
	hodlhodl                hodlPositionSource
	bisq                    bisqPositionSource
	peach                   peachPositionSource
	peachFactory            peachClientResolver
	resolver                paymentResolver
	robosats                roboSatsOrderSource
	hedge                   hedgeCloseSource
	reviews                 reviewFlagger
	telegram                tradeChatRegistrar
	anomaly                 anomalyNotifier
	recoverer               TradeflowRecoverer
	recoveryGracePeriod     time.Duration
	bisqFiatEscalationDelay time.Duration
	bisqFiatEscalationMu    sync.Mutex
	bisqFiatEscalations     map[string]bisqFiatEscalationState
	bisqReleaseAnomalyMu    sync.Mutex
	bisqReleaseAnomalies    map[string]anomalyDeliveryState
	fiatArrivedAlertAfter   time.Duration
	fiatArrivedMu           sync.Mutex
	fiatArrived             map[uint]fiatArrivedState
	now                     func() time.Time
}

// NewHealthChecker creates a health checker. recoverer drives recovery of stuck
// tradeflow rows; it may be nil to disable tradeflow recovery (those states then
// no-op rather than erroring).
func NewHealthChecker(repo *db.TransactionRepository, btc *bitcoin.NetworkDataFetcher, hh *hodlhodl.Client, recoverer TradeflowRecoverer) *HealthChecker {
	h := &HealthChecker{
		hodlhodl:                hh,
		recoverer:               recoverer,
		recoveryGracePeriod:     defaultRecoveryGracePeriod,
		bisqFiatEscalationDelay: defaultBisqFiatEscalationDelay,
		bisqFiatEscalations:     make(map[string]bisqFiatEscalationState),
		bisqReleaseAnomalies:    make(map[string]anomalyDeliveryState),
		fiatArrivedAlertAfter:   defaultFiatArrivedAlertAfter,
		fiatArrived:             make(map[uint]fiatArrivedState),
		now:                     time.Now,
	}
	if repo != nil {
		h.repo = repo
		h.reviews = repo
	}
	if btc != nil {
		h.btc = btc
	}
	return h
}

// WithRecoveryGracePeriod overrides the default grace period (e.g. from env).
func (h *HealthChecker) WithRecoveryGracePeriod(d time.Duration) *HealthChecker {
	if d > 0 {
		h.recoveryGracePeriod = d
	}
	return h
}

// WithBisqFiatEscalationDelay configures how long a Bisq fiat-sent signal must
// remain unmatched before alerting the operator. Zero or negative disables it.
func (h *HealthChecker) WithBisqFiatEscalationDelay(d time.Duration) *HealthChecker {
	h.bisqFiatEscalationDelay = d
	return h
}

// WithFiatArrivedAlertAfter configures how long a row may sit in
// DexFiatHasArrived (fiat matched, BTC release not yet recorded) before an
// operator alert. Zero or negative disables it.
func (h *HealthChecker) WithFiatArrivedAlertAfter(d time.Duration) *HealthChecker {
	h.fiatArrivedAlertAfter = d
	return h
}

// WithPaymentResolver wires the resolver used to drive the Robosats trade-chat conversation
// (send the payment-details request, capture the counterparty's reply). Without it, chat-venue
// rows simply no-op in the post-take checks.
func (h *HealthChecker) WithPaymentResolver(r *dexaccount.PaymentResolver) *HealthChecker {
	h.resolver = r
	if r != nil {
		h.robosats = r
	}
	return h
}

// WithMostro wires read-only daemon and wallet reconciliation.
func (h *HealthChecker) WithMostro(m mostroReconciler) *HealthChecker {
	h.mostro = m
	return h
}

// WithTelegramRelay wires the trade-chat relay and anomaly notifier.
func (h *HealthChecker) WithTelegramRelay(svc *dexnotify.Service, anomaly *dexnotify.AnomalyNotifier) *HealthChecker {
	if svc == nil {
		h.telegram = nil
	} else {
		h.telegram = svc
	}
	if anomaly == nil {
		h.anomaly = nil
	} else {
		h.anomaly = anomaly
	}
	return h
}

// WithBisq wires the bisq1 client used for structured-venue anomaly checks.
func (h *HealthChecker) WithBisq(bq *bisq.Client) *HealthChecker {
	if bq == nil {
		h.bisq = nil
	} else {
		h.bisq = bq
	}
	return h
}

// WithPeach wires a static Peach client for contract monitoring & release verification.
func (h *HealthChecker) WithPeach(p peachPositionSource) *HealthChecker {
	h.peach = p
	return h
}

// WithPeachFactory wires a hot-reloading Peach client factory for contract monitoring.
func (h *HealthChecker) WithPeachFactory(f func(ctx context.Context) (*peach.Client, error)) *HealthChecker {
	h.peachFactory = f
	return h
}

func (h *HealthChecker) resolvePeach(ctx context.Context) (peachPositionSource, error) {
	if h.peachFactory != nil {
		return h.peachFactory(ctx)
	}
	if h.peach != nil {
		return h.peach, nil
	}
	return nil, fmt.Errorf("peach client is not configured")
}

// WithHedgeCloser wires the futures hedge closer used to unwind the
// counter-hedge before a released row completes. Without it, rows carrying an
// open hedge cannot complete (they error until a closer is configured); rows
// without a hedge complete on DEX evidence alone.
func (h *HealthChecker) WithHedgeCloser(s *cexaccount.Service) *HealthChecker {
	if s == nil {
		h.hedge = nil
	} else {
		h.hedge = s
	}
	return h
}

// AfterTake runs while the admitting worker still owns the financial lock.
// Never propagate an unwind failure as a failed DEX take or relay. The
// periodic worker resumes from durable intent on timeout or restart.
func (h *HealthChecker) AfterTake(parent context.Context, id uint) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	tx, err := h.repo.GetTransaction(id)
	if err == nil && tx != nil && !tx.TransactionComplete && tx.TradeMode != "hedgeless_double_collateral" {
		err = h.verify(ctx, tx)
	}
	if err != nil {
		log.Printf("healthcheck: post-take tx %d: %v", id, err)
	}
}

// RunPeriodic executes healthcheck on interval until ctx is cancelled.
func (h *HealthChecker) RunPeriodic(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := h.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("healthcheck: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Run finds all active and released-but-unverified transactions and runs a
// status-specific verification for each one.
func (h *HealthChecker) Run(ctx context.Context) error {
	transactions, err := h.repo.GetTransactionsForHealthcheck()
	if err != nil {
		return fmt.Errorf("healthcheck: failed to fetch transactions for verification: %w", err)
	}

	fiatArrived := make(map[uint]bool)
	for i := range transactions {
		tx := &transactions[i]
		if tx.Status == db.StatusDexFiatHasArrived {
			fiatArrived[tx.ID] = true
		}
		if err := db.WithLockedTrade(ctx, h.repo, tx, func(fresh *db.Transaction) error {
			if fresh.TransactionComplete {
				return nil
			}
			return h.verify(ctx, fresh)
		}); err != nil {
			// Log and continue — one failing transaction should not block the others.
			fmt.Printf("healthcheck: tx %d (%s): %v\n", tx.ID, tx.Status, err)
		}
	}
	h.forgetFiatArrived(fiatArrived)
	return nil
}

// verify dispatches to the appropriate scenario based on the current status.
func (h *HealthChecker) verify(ctx context.Context, tx *db.Transaction) error {
	if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil && meta.RefundHedge != nil {
		if meta.RefundHedge.Done {
			return nil // The operator was told and does the rest.
		}
		return h.hedgeReturnedBTC(ctx, tx, meta.RefundHedge.Proof)
	}
	if db.IsDurableRoboSats(tx) && tx.Status != db.StatusDexPositionTaken && tx.Status != db.StatusDexFiatHasArrived && tx.Status != db.StatusDexPositionReleased {
		return nil // The durable RoboSats runner owns funding, recovery and chat.
	}
	if db.BisqManaged(tx) && tx.Status != db.StatusDexPositionTaken && tx.Status != db.StatusDexFiatHasArrived && tx.Status != db.StatusDexPositionReleased {
		return nil // The versioned executor owns all pre-take financial actions.
	}
	switch tx.Status {
	case db.StatusTransactionNeedsReview:
		return nil // Unclassifiable legacy rows require explicit operator reconciliation.
	case db.StatusCexTradeflowStarted, db.StatusCexTradeSuccessful:
		return h.resumeExchangeTrade(ctx, tx)
	case db.StatusCexTradeflowNeedsReview, db.StatusHedgeFailedNeedsReview:
		return nil // The operator was told when the row entered this state.
	case db.StatusHedgelessTradeStarted, db.StatusHedgelessFundingInitiated:
		return nil // owned by tradeflow.RunRefillWorker; avoid competing money movement.
	case db.StatusHedgelessPreparationFailed:
		return nil // Terminal audit row; normally excluded by transaction_complete.
	case db.StatusLiquidityPreparationNeedsReview, db.StatusHedgelessFundingNeedsReview, db.StatusDexTakenFundingNeedsReview:
		return nil // Parked until durable external state is reconciled.
	case db.StatusCexCryptoWithdrawalInitiated:
		return h.verifyCexCryptoWithdrawalInitiated(ctx, tx)
	case db.StatusCexCryptoWithdrawalArrived:
		return h.verifyCexCryptoWithdrawalArrived(ctx, tx)
	case db.StatusDexPositionTaken:
		return h.verifyDexPositionTaken(ctx, tx)
	case db.StatusDexFiatHasArrived:
		return h.verifyDexFiatHasArrived(ctx, tx) // release itself is owned by dexrelease; observe only.
	case db.StatusDexPositionReleased:
		return h.verifyDexPositionReleased(ctx, tx)
	default:
		return fmt.Errorf("unknown status %q", tx.Status)
	}
}

// withinGrace reports whether a row is too fresh to recover — it may be a still-in-
// flight synchronous TradeFlow.Run rather than an abandoned cycle.
func (h *HealthChecker) withinGrace(tx *db.Transaction) bool {
	return time.Since(tx.UpdatedAt) < h.recoveryGracePeriod
}

// resumeExchangeTrade continues a trade that stopped before its BTC was sent. A trade
// that is already being checked needs no grace period.
func (h *HealthChecker) resumeExchangeTrade(ctx context.Context, tx *db.Transaction) error {
	if h.recoverer == nil {
		return nil
	}
	if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); (err != nil || meta.CheckingSince == nil) && h.withinGrace(tx) {
		return nil
	}
	return h.recoverer.ResumeExchangeTrade(ctx, tx)
}

// verifyCexCryptoWithdrawalInitiated is handled by dexrelay for bid tradeflow rows.
func (h *HealthChecker) verifyCexCryptoWithdrawalInitiated(_ context.Context, _ *db.Transaction) error {
	return nil
}

// verifyCexCryptoWithdrawalArrived is handled by dexrelay (confirmation + relay).
func (h *HealthChecker) verifyCexCryptoWithdrawalArrived(_ context.Context, _ *db.Transaction) error {
	return nil
}

// dexContractID extracts contract/trade/position id from DexOfferCreation.execution.
func dexContractID(tx *db.Transaction) (string, error) {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return "", fmt.Errorf("failed to parse DexOfferCreation: %w", err)
	}
	id := meta.ContractID()
	if id == "" {
		return "", fmt.Errorf("DexOfferCreation has no contract_id for tx %d", tx.ID)
	}
	return id, nil
}

// captureChatPayment drives the chat-venue conversation for a row: send the templated
// payment-details request once and store the counterparty's inbound reply on the row. The fiat
// controller reads counterparty_payment_info to match and decide release vs dispute.
func (h *HealthChecker) captureChatPayment(ctx context.Context, tx *db.Transaction) error {
	if h.resolver == nil {
		return nil
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return fmt.Errorf("captureChatPayment: %w", err)
	}
	orderID := meta.ContractID()
	if orderID == "" {
		return nil // offer not taken / no order id yet — nothing to capture
	}
	exchange := meta.Exchange()
	if exchange == "" {
		exchange = string(tx.Dex)
	}
	info, err := h.resolver.CaptureChatPayment(ctx, dexaccount.ChatRequest{
		Exchange:         exchange,
		OrderID:          orderID,
		ExpectedAmount:   strconv.FormatFloat(tx.FiatAmount, 'f', 2, 64),
		ExpectedCurrency: tx.FiatCurrency,
		PaymentMethod:    tx.PaymentMethod,
		TradeDirection:   tx.ChatTradeDirection(),
	})
	if err != nil {
		return fmt.Errorf("captureChatPayment: %w", err)
	}
	tx.CounterpartyPaymentInfo = info
	if err := h.repo.UpdateTransaction(tx); err != nil {
		return err
	}
	if h.telegram != nil {
		if err := h.telegram.RegisterTradeChat(ctx, exchange, orderID); err != nil {
			return fmt.Errorf("captureChatPayment: telegram relay: %w", err)
		}
	}
	return nil
}

func (h *HealthChecker) notifyAnomaly(ctx context.Context, exchange, tradeID, reason, detail string) error {
	if h.anomaly == nil {
		return nil
	}
	return h.anomaly.NotifyAnomaly(ctx, exchange, tradeID, reason, detail)
}

func (h *HealthChecker) bisqSale(ctx context.Context, tx *db.Transaction, id string) (*sale, error) {
	taken := tx.Status == db.StatusDexPositionTaken
	if h.bisq == nil {
		return &sale{followUp: func() error { return h.captureStructuredPayment(ctx, tx) }}, nil
	}
	trade, err := h.bisq.GetPosition(ctx, id)
	if err != nil {
		return nil, err
	}
	if trade == nil {
		return nil, fmt.Errorf("Bisq trade %s not found", id)
	}
	if trade.TradeID != "" && trade.TradeID != id {
		return nil, fmt.Errorf("Bisq trade identity mismatch")
	}
	s := &sale{running: true, settling: trade.IsPaymentReceivedMessageSent, returned: h.refundBisq(tx, trade), followUp: func() error {
		err := h.checkBisqDispute(ctx, tx, id, trade)
		if taken {
			err = errors.Join(err, h.captureStructuredPayment(ctx, tx), h.maybeEscalateBisqFiatSent(ctx, tx, id, trade))
		}
		return err
	}}
	switch {
	case trade.HasFailed || trade.ErrorMessage != "":
		s.problem, s.detail = "Bisq trade failed", valueOr(trade.ErrorMessage, "trade state="+trade.State)
	case trade.InDispute():
		s.problem, s.detail = "Bisq dispute: "+trade.DisputeState, fmt.Sprintf("phase=%s state=%s", trade.Phase, trade.State)
	}
	return s, nil
}

func (h *HealthChecker) captureStructuredPayment(ctx context.Context, tx *db.Transaction) error {
	if h.resolver == nil || len(tx.CounterpartyPaymentInfo) > 0 {
		return nil
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return nil
	}
	exchange := meta.Exchange()
	if exchange == "" {
		exchange = string(tx.Dex)
	}
	if !h.resolver.IsStructuredVenue(exchange) {
		return nil
	}
	info, err := h.resolver.FetchCounterparty(ctx, exchange, meta.Execution)
	if err != nil {
		return nil // pending contracts retry next tick
	}
	if len(info) == 0 {
		return nil
	}
	tx.CounterpartyPaymentInfo = info
	return h.repo.UpdateTransaction(tx)
}

func (h *HealthChecker) maybeEscalateBisqFiatSent(ctx context.Context, tx *db.Transaction, tradeID string, trade *bisq.Trade) error {
	if h.bisqFiatEscalationDelay <= 0 || h.anomaly == nil || !trade.FiatSent() {
		return nil
	}
	now := time.Now()
	if h.now != nil {
		now = h.now()
	}

	h.bisqFiatEscalationMu.Lock()
	if h.bisqFiatEscalations == nil {
		h.bisqFiatEscalations = make(map[string]bisqFiatEscalationState)
	}
	state, observed := h.bisqFiatEscalations[tradeID]
	if !observed {
		h.bisqFiatEscalations[tradeID] = bisqFiatEscalationState{firstSeen: now}
		h.bisqFiatEscalationMu.Unlock()
		return nil
	}
	if state.notified || state.notifying || now.Sub(state.firstSeen) < h.bisqFiatEscalationDelay || !h.anomaly.Enabled() {
		h.bisqFiatEscalationMu.Unlock()
		return nil
	}
	state.notifying = true
	h.bisqFiatEscalations[tradeID] = state
	h.bisqFiatEscalationMu.Unlock()

	waiting := now.Sub(state.firstSeen).Round(time.Minute)
	detail := fmt.Sprintf("phase=%s state=%s fiat=%.2f %s fiat_sent_observed_for=%s",
		trade.Phase, trade.State, tx.FiatAmount, tx.FiatCurrency, waiting)
	err := h.notifyAnomaly(ctx, string(tx.Dex), tradeID,
		"buyer marked fiat sent but no bank notification matched; verify receipt manually before release", detail)

	h.bisqFiatEscalationMu.Lock()
	state = h.bisqFiatEscalations[tradeID]
	state.notifying = false
	if err == nil {
		state.notified = true
	}
	h.bisqFiatEscalations[tradeID] = state
	h.bisqFiatEscalationMu.Unlock()
	return err
}

func (h *HealthChecker) notifyBisqReleaseAnomalyOnce(ctx context.Context, tx *db.Transaction, tradeID, kind, reason, detail string) error {
	return h.notifyAnomalyOnce(ctx, tx, tradeID, kind, reason, detail)
}

// notifyAnomalyOnce sends one alert per (trade, kind) per process. A failed or
// disabled delivery is not recorded, so the next tick retries it.
func (h *HealthChecker) notifyAnomalyOnce(ctx context.Context, tx *db.Transaction, tradeID, kind, reason, detail string) error {
	return h.notifyAnomalyPeriodic(ctx, tx, tradeID, kind, reason, detail, 0)
}

// notifyAnomalyPeriodic sends an alert per (trade, kind) and, when interval > 0,
// repeats it after interval elapses so unresolved live-exposure alerts do not
// go silent after a single notification.
func (h *HealthChecker) notifyAnomalyPeriodic(ctx context.Context, tx *db.Transaction, tradeID, kind, reason, detail string, interval time.Duration) error {
	if h.anomaly == nil {
		return nil
	}
	now := h.nowTime()
	key := tradeID + "\x00" + kind

	h.bisqReleaseAnomalyMu.Lock()
	if h.bisqReleaseAnomalies == nil {
		h.bisqReleaseAnomalies = make(map[string]anomalyDeliveryState)
	}
	state := h.bisqReleaseAnomalies[key]
	recentlySent := state.notified && (interval <= 0 || now.Sub(state.lastSent) < interval)
	if recentlySent || state.notifying || !h.anomaly.Enabled() {
		h.bisqReleaseAnomalyMu.Unlock()
		return nil
	}
	state.notifying = true
	h.bisqReleaseAnomalies[key] = state
	h.bisqReleaseAnomalyMu.Unlock()

	err := h.notifyAnomaly(ctx, string(tx.Dex), tradeID, reason, detail)

	h.bisqReleaseAnomalyMu.Lock()
	state = h.bisqReleaseAnomalies[key]
	state.notifying = false
	if err == nil {
		state.notified = true
		state.lastSent = now
	}
	h.bisqReleaseAnomalies[key] = state
	h.bisqReleaseAnomalyMu.Unlock()
	return err
}

// unwindTakenHedge closes any open futures hedge once the DEX offer is taken.
//
// The funded sale fixes the fiat price. A trade that stops afterwards is handled in
// ended_sale.go.
func (h *HealthChecker) unwindTakenHedge(ctx context.Context, tx *db.Transaction) error {
	leg, err := hedgeOpenLegOf(tx)
	if err == nil && leg == nil {
		return nil
	}
	if hedgeCloseVerified(tx) {
		return nil
	}
	_, closeErr := h.ensureHedgeClosed(ctx, tx)
	return closeErr
}

// verifyDexPositionTaken monitors an already-taken, durably funded DEX trade
// and immediately unwinds its pre-take futures hedge (deliberate design: once
// the offer is taken, the fiat sale price is locked in and the short is no
// longer needed). Venue paid/sent flags are informational only: only bank-side
// evidence may advance the row to DexFiatHasArrived and authorize BTC release.
func (h *HealthChecker) verifyDexPositionTaken(ctx context.Context, tx *db.Transaction) error {
	if err := h.followSale(ctx, tx); err != nil {
		return fmt.Errorf("verifyDexPositionTaken: %w", err)
	}
	return nil
}

func (h *HealthChecker) hodlHodlSale(ctx context.Context, tx *db.Transaction, id string) (*sale, error) {
	if h.hodlhodl == nil {
		return nil, fmt.Errorf("hodlhodl client is not configured")
	}
	contract, err := h.hodlhodl.GetContract(ctx, id)
	if err != nil {
		return nil, err
	}
	if contract == nil {
		return nil, fmt.Errorf("missing HodlHodl contract")
	}
	s := &sale{running: true, returned: h.refundOnChain(tx)}
	switch contract.Status {
	case hodlhodl.ContractDisputed, hodlhodl.ContractCanceled, hodlhodl.ContractResolved:
		s.problem = "HodlHodl contract " + string(contract.Status)
	}
	return s, nil
}

func (h *HealthChecker) mostroSale(ctx context.Context, tx *db.Transaction) (*sale, error) {
	taken := tx.Status == db.StatusDexPositionTaken
	complete, err := h.reconcileMostro(ctx, tx)
	switch {
	case errors.Is(err, mostro.ErrNeedsReview):
		return &sale{problem: err.Error(), returned: h.refundLightning(tx)}, nil
	case err != nil:
		return nil, err
	case complete && taken:
		return nil, fmt.Errorf("mostro: unexpected settlement before recorded fiat receipt")
	}
	return &sale{running: true, followUp: func() error {
		if !taken {
			return nil
		}
		if h.resolver == nil {
			return fmt.Errorf("mostro: payment chat resolver is not configured")
		}
		return h.captureChatPayment(ctx, tx)
	}}, nil
}

func (h *HealthChecker) bisq2Sale(ctx context.Context, tx *db.Transaction, id string) (*sale, error) {
	if h.BisqEasyState == nil {
		return nil, fmt.Errorf("bisq2: trade state source unavailable")
	}
	state, ended, err := h.BisqEasyState(ctx, id)
	if err != nil {
		return nil, err
	}
	s := &sale{running: true, returned: neverSent(tx), followUp: func() error {
		if tx.Status != db.StatusDexPositionTaken {
			return nil
		}
		return h.captureChatPayment(ctx, tx)
	}}
	if ended {
		s.problem = "Bisq 2 trade " + state
	}
	return s, nil
}

// verifyDexPositionReleased connects to the DEX specified in tx.Dex and checks
// whether the BTC has actually been released to the buyer.
func (h *HealthChecker) verifyDexPositionReleased(ctx context.Context, tx *db.Transaction) error {
	if tx.TransactionComplete {
		return nil
	}
	// A release may beat both post-take checks. Close independently of
	// publication, confirmation or buyer payout before evaluating completion.
	if closed, err := h.ensureHedgeClosed(ctx, tx); err != nil || !closed {
		return err
	}
	// DEX release and hedgeless pool restoration are independent lifecycles.
	// Do not mark the transaction complete while its security deposit is still
	// returning (or needs operator reconciliation).
	if tx.TradeMode == "hedgeless_double_collateral" && tx.BTCPoolRefillStatus != "restored" {
		return nil
	}
	switch tx.Dex {
	case db.DexHodlHodl:
		if h.hodlhodl == nil {
			return fmt.Errorf("verifyDexPositionReleased: hodlhodl client is not configured")
		}
		contractID, err := dexContractID(tx)
		if err != nil {
			return fmt.Errorf("verifyDexPositionReleased: %w", err)
		}
		completed, err := h.hodlhodl.IsContractCompleted(ctx, contractID)
		if err != nil {
			return fmt.Errorf("verifyDexPositionReleased: %w", err)
		}
		if completed {
			if err := h.completeReleasedTransaction(ctx, tx); err != nil {
				return fmt.Errorf("verifyDexPositionReleased: %w", err)
			}
		}
	case db.DexBisq2:
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil || !meta.HasBisqEasyDelivery(tx.CexToDexWithdrawalTxDetails) {
			return fmt.Errorf("bisq2: incomplete payment proof")
		}
		if _, err = db.ValidateFiatArrivalEvidence(tx); err != nil {
			return err
		}
		if h.BisqEasyConfirmed == nil {
			return fmt.Errorf("bisq2: completion source unavailable")
		}
		confirmed, err := h.BisqEasyConfirmed(ctx, meta.ContractID())
		if err != nil || !confirmed {
			return err
		}
		return h.completeReleasedTransaction(ctx, tx)
	case db.DexBisq:
		return h.verifyBisqPositionReleased(ctx, tx)
	case db.DexMostro:
		complete, err := h.reconcileMostro(ctx, tx)
		if err != nil {
			return err
		}
		if complete {
			if err := h.completeReleasedTransaction(ctx, tx); err != nil {
				return fmt.Errorf("verifyDexPositionReleased: %w", err)
			}
		}
	case db.DexRoboSats:
		return h.verifyRoboSatsPositionReleased(ctx, tx)
	case db.DexPeachBitcoin:
		return h.verifyPeachPositionReleased(ctx, tx)
	default:
		return fmt.Errorf("verifyDexPositionReleased: unknown DEX %q", tx.Dex)
	}
	return nil
}

func (h *HealthChecker) reconcileMostro(ctx context.Context, tx *db.Transaction) (bool, error) {
	if h.mostro == nil {
		return false, fmt.Errorf("mostro: reconciliation is not configured")
	}
	ref, err := dexContractID(tx)
	if err != nil {
		return false, err
	}
	complete, err := h.mostro.Reconcile(ctx, uint64(tx.ID), ref)
	stopped := errors.Is(err, mostro.ErrNeedsReview)
	if err != nil && (!stopped || tx.Status == db.StatusDexPositionReleased) { // Before the release, saleStopped tells the operator.
		err = errors.Join(err, h.notifyAnomalyOnce(ctx, tx, ref, fmt.Sprintf("mostro_reconciliation:%t", stopped), "mostro reconciliation failed", err.Error()))
	}
	return complete && err == nil, err
}

func (h *HealthChecker) WithBisqPayoutConfirmations(n int) *HealthChecker {
	h.bisqPayoutConfirmations = max(1, n)
	return h
}

func (h *HealthChecker) verifyBisqPositionReleased(ctx context.Context, tx *db.Transaction) error {
	if tx.TransactionComplete {
		return nil
	}
	if h.bisq == nil {
		return fmt.Errorf("verifyBisqPositionReleased: bisq client is not configured")
	}
	tradeID, err := dexContractID(tx)
	if err != nil {
		return fmt.Errorf("verifyBisqPositionReleased: %w", err)
	}
	trade, err := h.bisq.GetPosition(ctx, tradeID)
	if err != nil {
		return fmt.Errorf("verifyBisqPositionReleased: get trade: %w", err)
	}
	if trade == nil {
		return fmt.Errorf("verifyBisqPositionReleased: trade %s not found", tradeID)
	}
	if trade.TradeID != tradeID {
		return fmt.Errorf("verifyBisqPositionReleased: trade identity mismatch for %s", tradeID)
	}
	if trade.HasFailed || strings.TrimSpace(trade.ErrorMessage) != "" {
		detail := fmt.Sprintf("phase=%s state=%s error=%s", trade.Phase, trade.State, strings.TrimSpace(trade.ErrorMessage))
		return h.notifyBisqReleaseAnomalyOnce(ctx, tx, tradeID, "trade_failure", "bisq payout verification failed", detail)
	}
	if trade.InDispute() {
		return h.checkBisqDispute(ctx, tx, tradeID, trade)
	}
	if !trade.PayoutPublished() {
		return nil
	}
	payoutTxID := strings.TrimSpace(trade.PayoutTxID)
	if payoutTxID == "" {
		return nil
	}

	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return fmt.Errorf("verifyBisqPositionReleased: %w", err)
	}
	deposit := dexaccount.StringField(meta.Execution, "deposit_tx_id")
	if deposit == "" || !strings.EqualFold(deposit, trade.DepositTxID) {
		return fmt.Errorf("verifyBisqPositionReleased: missing or mismatched trade deposit for %s", tradeID)
	}
	if offer := dexaccount.StringField(meta.Execution, "offer_id"); offer != "" && trade.OfferID != offer {
		return fmt.Errorf("verifyBisqPositionReleased: mismatched offer for %s", tradeID)
	}
	persistedTxID := dexaccount.StringField(meta.Execution, "release_tx_id")
	if persistedTxID != "" && !strings.EqualFold(persistedTxID, payoutTxID) {
		detail := fmt.Sprintf("persisted_release_tx_id=%s daemon_payout_tx_id=%s", persistedTxID, payoutTxID)
		return h.notifyBisqReleaseAnomalyOnce(ctx, tx, tradeID, "payout_txid_mismatch", "bisq payout txid mismatch", detail)
	}
	if h.btc == nil {
		return fmt.Errorf("verifyBisqPositionReleased: bitcoin transaction source is not configured")
	}
	chainTx, err := h.btc.FetchTransaction(ctx, payoutTxID)
	if err != nil {
		return fmt.Errorf("verifyBisqPositionReleased: fetch payout transaction: %w", err)
	}
	if chainTx == nil {
		return nil
	}
	if returnedTxID := strings.TrimSpace(chainTx.TxID); returnedTxID != "" && !strings.EqualFold(returnedTxID, payoutTxID) {
		detail := fmt.Sprintf("daemon_payout_tx_id=%s chain_result_tx_id=%s", payoutTxID, returnedTxID)
		return h.notifyBisqReleaseAnomalyOnce(ctx, tx, tradeID, "chain_txid_mismatch", "bitcoin lookup returned a different payout txid", detail)
	}
	// A mempool observation can disappear or be replaced. Keep polling and
	// keep settlement open until the exact payout has been mined.
	if !chainTx.Confirmed || chainTx.Confirmations < max(1, h.bisqPayoutConfirmations) || strings.TrimSpace(chainTx.TxID) == "" {
		return nil
	}

	// A normal Bisq payout spends only the trade's multisig deposit.
	if len(chainTx.InputTxIDs) != 1 || !strings.EqualFold(chainTx.InputTxIDs[0], deposit) {
		return fmt.Errorf("verifyBisqPositionReleased: payout does not spend the recorded deposit for %s", tradeID)
	}
	verifiedAt := time.Now().UTC()
	if h.now != nil {
		verifiedAt = h.now().UTC()
	}
	meta.Execution["release_tx_id"] = payoutTxID
	meta.Execution["release_verified_at"] = verifiedAt.Format(time.RFC3339)
	meta.Execution["release_chain_status"] = "confirmed"
	meta.Execution["release_confirmations"] = chainTx.Confirmations
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return fmt.Errorf("verifyBisqPositionReleased: marshal execution metadata: %w", err)
	}
	tx.DexOfferCreation = raw
	closed, err := h.ensureHedgeClosed(ctx, tx)
	if err != nil {
		return fmt.Errorf("verifyBisqPositionReleased: hedge close: %w", err)
	}
	if !closed {
		// The futures short is still open: keep the row (and its DEX
		// verification, persisted with the close progress) for the next tick
		// instead of reporting done while exposure accrues.
		return nil
	}
	tx.SetStatus(db.StatusDexPositionReleased, "")
	tx.TransactionComplete = true
	if err := h.repo.UpdateTransaction(tx); err != nil {
		tx.TransactionComplete = false
		return fmt.Errorf("verifyBisqPositionReleased: persist verification: %w", err)
	}
	return nil
}

// flagForReview puts an operator-facing reason on the row (shown in the
// transactions log) without changing its status, so fiat matching, release and
// release verification keep running. Skipped when the reason is already set.
func (h *HealthChecker) flagForReview(ctx context.Context, tx *db.Transaction, reason string) error {
	if h.reviews == nil || tx.ID == 0 {
		return nil
	}
	if tx.StatusReason != nil && *tx.StatusReason == reason {
		return nil
	}
	updated, err := h.reviews.FlagTransactionForReview(ctx, tx.ID, tx.Status, reason)
	if err != nil {
		return err
	}
	if updated {
		tx.StatusReason = &reason
	}
	return nil
}

// checkBisqDispute alerts once per (trade, dispute state) when the daemon
// reports mediation, arbitration or refund handling, and once when the trade
// period is over (the point where the peer may open mediation; this signal also
// works on daemons without the dispute_state patch). The row is flagged for
// review but keeps its status.
func (h *HealthChecker) checkBisqDispute(ctx context.Context, tx *db.Transaction, tradeID string, trade *bisq.Trade) error {
	var kind, reason, review string
	switch {
	case trade.InDispute():
		kind = "dispute:" + trade.DisputeState
		reason = "bisq trade in dispute (" + trade.DisputeState + "); handle mediation/arbitration in Bisq"
		review = "Bisq dispute: " + trade.DisputeState
	case trade.TradePeriodOver():
		kind = "trade_period_over"
		reason = "bisq trade period is over; peer may open mediation"
		review = "Bisq trade period over"
	default:
		return nil
	}
	detail := fmt.Sprintf("tx=%d status=%s dispute_state=%s trade_period_state=%s phase=%s state=%s fiat=%.2f %s",
		tx.ID, tx.Status, valueOr(trade.DisputeState, "unknown"), valueOr(trade.TradePeriodState, "unknown"),
		trade.Phase, trade.State, tx.FiatAmount, tx.FiatCurrency)
	return errors.Join(
		h.flagForReview(ctx, tx, review),
		h.notifyAnomalyOnce(ctx, tx, tradeID, kind, reason, detail),
	)
}

func valueOr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// verifyDexFiatHasArrived observes pending BTC releases (dexrelease owns the
// release itself) and backstops closing any open futures hedge if fiat arrived
// before the first post-take healthcheck tick unwound it. It alerts when the
// release is not recorded within fiatArrivedAlertAfter, or when the trade stops
// on the DEX while the release is pending.
func (h *HealthChecker) verifyDexFiatHasArrived(ctx context.Context, tx *db.Transaction) error {
	err := h.checkFiatArrivedStale(ctx, tx)
	if saleErr := h.followSale(ctx, tx); saleErr != nil {
		err = errors.Join(err, fmt.Errorf("verifyDexFiatHasArrived: %w", saleErr))
	}
	return err
}

// checkFiatArrivedStale alerts once when a row has been in DexFiatHasArrived for
// longer than fiatArrivedAlertAfter. The clock starts at the row's updated_at
// (restart-safe) and is not moved by later updates while the row stays there.
func (h *HealthChecker) checkFiatArrivedStale(ctx context.Context, tx *db.Transaction) error {
	if h.fiatArrivedAlertAfter <= 0 || h.anomaly == nil {
		return nil
	}
	now := time.Now()
	if h.now != nil {
		now = h.now()
	}

	h.fiatArrivedMu.Lock()
	if h.fiatArrived == nil {
		h.fiatArrived = make(map[uint]fiatArrivedState)
	}
	state, observed := h.fiatArrived[tx.ID]
	if !observed {
		state.since = tx.UpdatedAt
		if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil && meta.AwaitingBuyerSince != nil {
			state.since = *meta.AwaitingBuyerSince
		}
		if state.since.IsZero() || state.since.After(now) {
			state.since = now
		}
		h.fiatArrived[tx.ID] = state
	}
	if state.notified || state.notifying || now.Sub(state.since) < h.fiatArrivedAlertAfter || !h.anomaly.Enabled() {
		h.fiatArrivedMu.Unlock()
		return nil
	}
	state.notifying = true
	h.fiatArrived[tx.ID] = state
	h.fiatArrivedMu.Unlock()

	tradeID, err := dexContractID(tx)
	if err != nil {
		tradeID = fmt.Sprintf("tx-%d", tx.ID)
	}
	detail := fmt.Sprintf("tx=%d fiat=%.2f %s waiting=%s", tx.ID, tx.FiatAmount, tx.FiatCurrency, now.Sub(state.since).Round(time.Minute))
	if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil {
		if releaseErr := dexaccount.StringField(meta.Execution, "release_error"); releaseErr != "" {
			detail += " release_error=" + releaseErr
		}
	}
	err = h.notifyAnomaly(ctx, string(tx.Dex), tradeID,
		"fiat arrived but BTC release not recorded; check the release and the venue", detail)

	h.fiatArrivedMu.Lock()
	state = h.fiatArrived[tx.ID]
	state.notifying = false
	if err == nil {
		state.notified = true
	}
	h.fiatArrived[tx.ID] = state
	h.fiatArrivedMu.Unlock()
	return err
}

// forgetFiatArrived drops timers for rows that left DexFiatHasArrived, so a row
// that re-enters the status starts a fresh timer.
func (h *HealthChecker) forgetFiatArrived(current map[uint]bool) {
	h.fiatArrivedMu.Lock()
	defer h.fiatArrivedMu.Unlock()
	for id, state := range h.fiatArrived {
		if !current[id] && !state.notifying {
			delete(h.fiatArrived, id)
		}
	}
}

// roboSaleActive reports whether the BTC of our sale is locked for the buyer or paid out.
func roboSaleActive(pos *robosats.Position, ref string) bool {
	if pos == nil || pos.ID == "" || !(ref == pos.ID || strings.HasSuffix(ref, ":"+pos.ID)) || !pos.IsSeller || !pos.IsTaker {
		return false
	}
	switch pos.Status {
	case robosats.StatusSendingFiat, robosats.StatusFiatSent:
		return pos.EscrowLocked
	case robosats.StatusSendingSats, robosats.StatusSuccessfulTrade, robosats.StatusFailedLightning:
		return true
	}
	return false
}

// roboSatsSale reads a funded RoboSats trade. Durable RoboSats chat is driven by
// RunRoboSatsWorker; legacy rows still run captureChatPayment here.
func (h *HealthChecker) roboSatsSale(ctx context.Context, tx *db.Transaction, ref string) (*sale, error) {
	taken := tx.Status == db.StatusDexPositionTaken
	chat := func() error {
		if !taken || db.IsDurableRoboSats(tx) {
			return nil
		}
		return h.captureChatPayment(ctx, tx)
	}
	if h.robosats == nil {
		return &sale{followUp: chat}, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, roboSatsOrderCheckTimeout)
	defer cancel()
	pos, err := h.robosats.RoboSatsOrder(checkCtx, tx.ID, ref)
	if err != nil {
		return nil, fmt.Errorf("get RoboSats order: %w", err)
	}
	if pos == nil {
		return &sale{followUp: chat}, nil
	}
	s := &sale{running: roboSaleActive(pos, ref), detail: strings.TrimSpace(pos.StatusMessage), returned: h.refundLightning(tx), followUp: func() error {
		if !taken {
			return nil
		}
		return errors.Join(chat(), h.checkRoboSatsEarlySettlement(ctx, tx, ref, pos), h.maybeEscalateRoboSatsFiatSent(ctx, tx, ref, pos))
	}}
	switch pos.Status {
	case robosats.StatusInDispute, robosats.StatusWaitDisputeResolution,
		robosats.StatusMakerLostDispute, robosats.StatusTakerLostDispute:
		s.problem = fmt.Sprintf("RoboSats dispute: order status %d", pos.Status)
	case robosats.StatusExpired, robosats.StatusCancelled, robosats.StatusCollaborativeCancel:
		s.problem = fmt.Sprintf("RoboSats order ended unexpectedly: status %d", pos.Status)
	}
	return s, nil
}

// checkRoboSatsEarlySettlement alerts once if the buyer gets the BTC before the program
// recorded his payment.
func (h *HealthChecker) checkRoboSatsEarlySettlement(ctx context.Context, tx *db.Transaction, ref string, pos *robosats.Position) error {
	switch pos.Status {
	case robosats.StatusSendingSats, robosats.StatusSuccessfulTrade, robosats.StatusFailedLightning:
	default:
		return nil
	}
	detail := fmt.Sprintf("tx=%d status=%s order_status=%d fiat=%.2f %s %s",
		tx.ID, tx.Status, pos.Status, tx.FiatAmount, tx.FiatCurrency, strings.TrimSpace(pos.StatusMessage))
	return errors.Join(
		h.flagForReview(ctx, tx, fmt.Sprintf("RoboSats unexpected settlement: status %d", pos.Status)),
		h.notifyAnomalyOnce(ctx, tx, ref, fmt.Sprintf("robosats_taken_status:%d", pos.Status),
			"robosats order moved to settlement before recorded fiat arrival", strings.TrimSpace(detail)),
	)
}

func (h *HealthChecker) maybeEscalateRoboSatsFiatSent(ctx context.Context, tx *db.Transaction, ref string, pos *robosats.Position) error {
	if h.bisqFiatEscalationDelay <= 0 || h.anomaly == nil || pos.Status != robosats.StatusFiatSent {
		return nil
	}
	now := time.Now()
	if h.now != nil {
		now = h.now()
	}
	key := "robosats:" + ref

	h.bisqFiatEscalationMu.Lock()
	if h.bisqFiatEscalations == nil {
		h.bisqFiatEscalations = make(map[string]bisqFiatEscalationState)
	}
	state, observed := h.bisqFiatEscalations[key]
	if !observed {
		h.bisqFiatEscalations[key] = bisqFiatEscalationState{firstSeen: now}
		h.bisqFiatEscalationMu.Unlock()
		return nil
	}
	if state.notified || state.notifying || now.Sub(state.firstSeen) < h.bisqFiatEscalationDelay || !h.anomaly.Enabled() {
		h.bisqFiatEscalationMu.Unlock()
		return nil
	}
	state.notifying = true
	h.bisqFiatEscalations[key] = state
	h.bisqFiatEscalationMu.Unlock()

	waiting := now.Sub(state.firstSeen).Round(time.Minute)
	detail := fmt.Sprintf("tx=%d order_status=%d fiat=%.2f %s fiat_sent_observed_for=%s",
		tx.ID, pos.Status, tx.FiatAmount, tx.FiatCurrency, waiting)
	err := h.notifyAnomaly(ctx, string(tx.Dex), ref,
		"buyer marked fiat sent on RoboSats but fiat receipt is not yet confirmed; verify receipt manually before release", detail)

	h.bisqFiatEscalationMu.Lock()
	state = h.bisqFiatEscalations[key]
	state.notifying = false
	if err == nil {
		state.notified = true
	}
	h.bisqFiatEscalations[key] = state
	h.bisqFiatEscalationMu.Unlock()
	return err
}

// verifyRoboSatsPositionReleased completes the row once the coordinator reports
// the trade finished (escrow settled to the buyer). A dispute, expiry or
// cancellation after our release alerts once per order status and flags the row.
func (h *HealthChecker) verifyRoboSatsPositionReleased(ctx context.Context, tx *db.Transaction) error {
	if tx.TransactionComplete {
		return nil
	}
	if h.robosats == nil {
		return fmt.Errorf("verifyRoboSatsPositionReleased: robosats order source is not configured")
	}
	ref, err := dexContractID(tx)
	if err != nil {
		return fmt.Errorf("verifyRoboSatsPositionReleased: %w", err)
	}
	checkCtx, cancel := context.WithTimeout(ctx, roboSatsOrderCheckTimeout)
	pos, err := h.robosats.RoboSatsOrder(checkCtx, tx.ID, ref)
	cancel()
	if err != nil {
		return fmt.Errorf("verifyRoboSatsPositionReleased: get order: %w", err)
	}
	if pos == nil {
		return nil
	}
	_, expectedID := robosats.SplitTradeRef(ref)
	if !pos.MatchesSeller(expectedID, "") {
		return fmt.Errorf("verifyRoboSatsPositionReleased: order or participant mismatch for %s", ref)
	}
	var reason, review string
	switch pos.Status {
	case robosats.StatusSuccessfulTrade:
		if err := h.completeReleasedTransaction(ctx, tx); err != nil {
			return fmt.Errorf("verifyRoboSatsPositionReleased: %w", err)
		}
		return nil
	case robosats.StatusSendingSats, robosats.StatusFailedLightning:
		// Seller escrow is already settled by the RoboSats coordinator before
		// buyer Lightning payout is attempted. Unwind any open futures hedge
		// immediately so delayed or failed buyer payout cannot leave an
		// uncovered short open, while continuing to monitor buyer payout until
		// StatusSuccessfulTrade.
		if _, err := h.ensureHedgeClosed(ctx, tx); err != nil {
			return fmt.Errorf("verifyRoboSatsPositionReleased: unwind hedge: %w", err)
		}
		if pos.Status == robosats.StatusFailedLightning {
			detail := fmt.Sprintf("tx=%d order_status=%d hedge_closed=%t %s",
				tx.ID, pos.Status, hedgeCloseVerified(tx), strings.TrimSpace(pos.StatusMessage))
			return h.notifyAnomalyOnce(ctx, tx, ref, fmt.Sprintf("robosats_status:%d", pos.Status),
				"robosats buyer lightning payout failed after seller escrow settled",
				strings.TrimSpace(detail))
		}
		return nil
	case robosats.StatusInDispute, robosats.StatusWaitDisputeResolution,
		robosats.StatusMakerLostDispute, robosats.StatusTakerLostDispute:
		reason = "robosats order in dispute after release"
		review = fmt.Sprintf("RoboSats dispute: order status %d", pos.Status)
	case robosats.StatusExpired, robosats.StatusCancelled, robosats.StatusCollaborativeCancel:
		reason = "robosats order expired or cancelled after release"
		review = fmt.Sprintf("RoboSats order ended without payout: status %d", pos.Status)
	default:
		return nil // still settling before escrow settlement; retry next tick
	}
	detail := fmt.Sprintf("tx=%d order_status=%d %s", tx.ID, pos.Status, strings.TrimSpace(pos.StatusMessage))
	return errors.Join(
		h.flagForReview(ctx, tx, review),
		h.notifyAnomalyOnce(ctx, tx, ref, fmt.Sprintf("robosats_status:%d", pos.Status), reason, detail),
	)
}

func (h *HealthChecker) peachSale(ctx context.Context, tx *db.Transaction, id string) (*sale, error) {
	client, err := h.resolvePeach(ctx)
	if err != nil {
		return nil, err
	}
	contract, err := client.GetContract(ctx, id)
	if err != nil {
		return nil, err
	}
	if contract == nil {
		return nil, fmt.Errorf("missing Peach contract")
	}
	status := func(names ...string) bool {
		return slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(contract.TradeStatus, name) })
	}
	s := &sale{running: true, returned: h.refundOnChain(tx), followUp: func() error {
		if tx.Status != db.StatusDexPositionTaken {
			return nil
		}
		return h.captureStructuredPayment(ctx, tx)
	}}
	switch {
	case contract.DisputeActive || status("dispute"):
		s.problem = "Peach dispute: " + valueOr(contract.DisputeReason, contract.TradeStatus)
	case contract.Canceled || status("tradeCanceled", "confirmCancelation"):
		s.problem, s.detail = "Peach contract canceled: "+contract.TradeStatus, "canceled_by="+strings.TrimSpace(contract.CanceledBy)
	case status("fundingAmountDifferent", "wrongAmountFundedOnContractRefundWaiting"):
		s.problem, s.detail = "Peach funding mismatch: "+contract.TradeStatus, fmt.Sprintf("amount=%d", contract.Amount)
	case status("paymentTooLate"):
		s.problem = "Peach buyer payment overdue"
	}
	return s, nil
}

func (h *HealthChecker) verifyPeachPositionReleased(ctx context.Context, tx *db.Transaction) error {
	if tx.TransactionComplete {
		return nil
	}
	client, err := h.resolvePeach(ctx)
	if err != nil {
		return fmt.Errorf("verifyPeachPositionReleased: %w", err)
	}
	contractID, err := dexContractID(tx)
	if err != nil {
		return fmt.Errorf("verifyPeachPositionReleased: %w", err)
	}
	contract, err := client.GetContract(ctx, contractID)
	if err != nil {
		return fmt.Errorf("verifyPeachPositionReleased: %w", err)
	}
	if contract == nil {
		return nil
	}
	if contract.DisputeActive || strings.EqualFold(contract.TradeStatus, "dispute") {
		return errors.Join(
			h.flagForReview(ctx, tx, "Peach dispute after release"),
			h.notifyAnomalyOnce(ctx, tx, contractID, "peach_release_dispute", "peach contract entered dispute after release", fmt.Sprintf("tx=%d status=%s", tx.ID, contract.TradeStatus)),
		)
	}
	if contract.TradeStatus == "tradeCompleted" || contract.TradeStatus == "rateUser" ||
		(contract.PaymentConfirmed != nil && strings.TrimSpace(contract.ReleaseTxID) != "") {
		if err := h.completeReleasedTransaction(ctx, tx); err != nil {
			return fmt.Errorf("verifyPeachPositionReleased: %w", err)
		}
	}
	return nil
}
