package tradeflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"commons/apierror"
	"commons/mmcapabilities"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/metrics"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

// Tunables for the guarded hedge retry. A hedge failure after the spot buy leaves
// the account holding unhedged BTC, so we retry a few times — but only after
// confirming with the venue that the failed attempt did not actually open the
// position (avoiding a double-open from a lost confirmation).
const (
	hedgeMaxAttempts = 3
	hedgeRetryDelay  = 750 * time.Millisecond
	// hedgeConfirmAttempts/hedgeConfirmInterval bound the post-place fill check: a
	// market hedge should be visible on the venue almost immediately, so a few
	// quick polls separate propagation lag from a phantom success.
	hedgeConfirmAttempts = 4
	hedgeConfirmInterval = 500 * time.Millisecond
)

// Order carries the parameters for a single arbitrage trade cycle. All fields
// must be supplied by the caller — hedge sizing and venue selection live in
// dexUnifiedApi/commons, not here.
type Order struct {
	// PlannedSpot pins the lot-rounded quantity and spend ceilings before
	// submission. The client ID derives from the transaction primary key.
	PlannedSpot    *pretrade.SpotBudget    `json:"planned_spot,omitempty"`
	MinProfitMinor int64                   `json:"min_profit_minor,omitempty"`
	FiatAccountID  int64                   `json:"fiat_account_id,omitempty"`
	SpotBinding    *cexaccount.SpotBinding `json:"spot_binding,omitempty"`
	// Provider is the CEX to trade on, e.g. "binance".
	Provider string
	// MarketSide is "bid" (buy BTC on CEX) or "ask" (sell BTC on CEX).
	MarketSide string
	// BTCAmount is the spot buy size in BTC.
	BTCAmount float64
	// FiatCurrency is the quote currency for the spot buy, e.g. "EUR".
	FiatCurrency string
	// RequiredCapital is the fiat capital needed (units of FiatCurrency): for
	// hedgefull, spot notional + hedge collateral + security deposit; for
	// hedgeless exchange-fiat check, fiat collateral only.
	RequiredCapital float64
	// RequiredBTCLiquidity is position plus security deposit. Used for hedgeless
	// LND pool reservation and for Swap_main2lightning Lightning liquidity checks
	// in any trade mode.
	RequiredBTCLiquidity float64
	// SecurityDepositBTC is carried separately for audit/UI detail.
	SecurityDepositBTC float64
	// HedgeVenue is the futures venue, e.g. "binance_futures".
	HedgeVenue string
	// HedgeInstrument optionally pins the perpetual contract (e.g. "BTCUSDC",
	// "PF_XBTEUR") resolved once at trade start so pre-trade, placement,
	// confirmation, and crash recovery all target the exact same contract.
	HedgeInstrument string
	// HedgeAccount optionally pins the futures API key / underlying exchange
	// account resolved once at trade start so pre-trade, placement, recovery,
	// and settlement all target the exact same exchange account.
	HedgeAccount *db.HedgeAccountIdentity `json:"hedge_account,omitempty"`
	// HedgeSide is "short" for a bid (we bought spot, now short the perp).
	HedgeSide string
	// HedgeNotionalBTC is the BTC notional to hedge.
	HedgeNotionalBTC float64
	// Leverage is the leverage to use on the hedge (Binance only; ignored by others).
	Leverage float64

	// OfferID is the DEX-native offer to execute. Hedgefull reaches it after the
	// CEX-funded wallet leg; hedgeless spends the pre-funded LND pool first.
	OfferID string
	// Dex is the DEX venue slug, e.g. "hodlhodl".
	Dex string
	// FiatAmount is the fiat notional for TakeOffer (HodlHodl).
	FiatAmount float64
	// TransactionID optionally updates an existing transaction row instead of creating one.
	TransactionID uint
	// SelectedOffer is an optional JSON snapshot of the chosen offer from the UI.
	SelectedOffer []byte
	// QuoteID is the Unified API execution quote bound to this trade.
	QuoteID string
	// roboStartBefore is set only for the first worker pass, never persisted.
	roboStartBefore time.Time
	// PaymentMethod is the canonical offer payment method the operator will use to pay the maker.
	PaymentMethod string
	// PaymentMethods is the offer's full accepted-method list; when PaymentMethod
	// is empty the highest-priority linked+active catalog entry is picked from it.
	PaymentMethods []string
	// TradeMode selects pre-trade permission semantics (hedgefull vs hedgeless).
	// Empty defaults to hedgefull_single_collateral.
	TradeMode string
	// ResolvedRoute is the immutable Unified API routing decision for this offer.
	// New HTTP executions require it; the small legacy fallback exists only for
	// in-process callers and old persisted transactions during rollout.
	ResolvedRoute *ResolvedRoute
	// RoutingFeeAllowanceSat is reserved and passed to LND for Lightning DEX
	// payments. Zero is normalized to the conservative default.
	RoutingFeeAllowanceSat int64
	// SwapOverheadSat records the estimated Boltz submarine-swap fee overhead
	// (lockup + funding fee - lightning output) paid by a hedgeless trade so
	// advanceRefill replenishes it instead of leaving a permanent pool shortfall.
	SwapOverheadSat int64
	// LightningLiquiditySource is the transactional setting snapshotted by the
	// API immediately before execution.
	LightningLiquiditySource string
	// CEXWithdrawalFeeBTC and SwapSafetyHeadroomBTC are explicit gross-up
	// inputs used by hedgefull RoboSats preparation.
	CEXWithdrawalFeeBTC   float64
	SwapSafetyHeadroomBTC float64
	// BisqPlan is the accepted Bisq v1 quote used to fund and take without
	// deriving amounts from CEX fills or wallet totals.
	BisqPlan *db.BisqExecutionPlan
	// IdempotencyKey is the client-generated key for this execution attempt.
	// Durable stores claim it before the first financial step: a retried key
	// replays the owning trade instead of trading again. Required for new
	// persisted executions; resumes carry TransactionID instead.
	IdempotencyKey string
}

// idempotencyStore is the durable claim/bind backend for general tradeflow
// keys (the tradeflow_idempotency_keys table). Stores that do not implement
// it (isolated unit-test fakes) keep legacy always-create behavior.
type idempotencyStore interface {
	ClaimTradeflowIdempotencyKey(ctx context.Context, key string) (existingTxID uint, claimed bool, err error)
	BindTradeflowIdempotencyKey(ctx context.Context, key string, txID uint, quoteID string) error
	ReleaseTradeflowIdempotencyKey(ctx context.Context, key string) error
}

// quoteBinder atomically binds an execution quote to its trade before any
// financial step. The durable repository implements it.
type quoteBinder interface {
	BindExecutionQuote(ctx context.Context, quoteID string, txID uint) error
}

type ResolvedRoute = db.ResolvedRoute

// Result bundles the outcomes of all steps in the CEX→wallet trade cycle.
type Result struct {
	TradeMode     string                      `json:"trade_mode"`
	SpotBuy       *cexaccount.SpotOrderResult `json:"spot_buy,omitempty"`
	Hedge         *cexaccount.HedgeOpenResult `json:"hedge,omitempty"`
	Withdrawal    *WithdrawalResult           `json:"withdrawal,omitempty"`
	DEXFunding    *DEXFundingResult           `json:"dex_funding,omitempty"`
	PoolRefill    *PoolRefillResult           `json:"pool_refill,omitempty"`
	TransactionID uint                        `json:"transaction_id,omitempty"`
}

// DEXFundingResult describes the BTC commitment made from the LND pool.
type DEXFundingResult struct {
	FeeSat      int64   `json:"-"` // Internal accounting, persisted in the relay receipt.
	Exchange    string  `json:"exchange"`
	Method      string  `json:"method"`
	AmountBTC   float64 `json:"amount_btc"`
	TxID        string  `json:"txid,omitempty"`
	PaymentHash string  `json:"payment_hash,omitempty"`
	Destination string  `json:"destination,omitempty"`
	Status      string  `json:"status"`
}

// PoolRefillResult reports the replacement spot/withdrawal state. Restoration
// is confirmed asynchronously from the LND wallet balance.
type PoolRefillResult struct {
	TargetBTC  float64 `json:"target_btc"`
	Status     string  `json:"status"`
	Attempt    int     `json:"attempt"`
	CurrentBTC float64 `json:"current_btc,omitempty"`
}

// WithdrawalResult is the trade-relevant subset of the withdrawal response.
type WithdrawalResult struct {
	Provider        string  `json:"provider"`
	WithdrawalID    string  `json:"withdrawal_id"`
	ClientRequestID string  `json:"client_request_id,omitempty"`
	WalletAddress   string  `json:"wallet_address"`
	AmountBTC       float64 `json:"amount_btc"`
	CexStatus       string  `json:"cex_status,omitempty"`
}

// Service is the subset of cexaccount.Service used by TradeFlow.
type Service interface {
	PreviewSpotBuy(context.Context, float64, pretrade.Params) error
	CheckHedgeSize(ctx context.Context, venue, instrument string, size, available, spotOverhead float64) error
	HedgeSizeWithin(ctx context.Context, venue, instrument string, maxBTC float64) (float64, error)
	CheckHedgeInstrument(context.Context, string, float64) error
	PrepareHedge(context.Context, pretrade.Params) error
	CheckSpotSize(float64) error
	CheckBinanceWithdrawal(ctx context.Context, grossBTC, maxCommissionBTC, maxNetworkFeeBTC float64) error
	PreTradeCheck(ctx context.Context, p pretrade.Params) (*pretrade.Report, error)
	MarketBuyBTC(ctx context.Context, btcAmount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error)
	OpenHedge(ctx context.Context, venue, side string, btcNotional, leverage float64, clientOrderID string) (*cexaccount.HedgeOpenResult, error)
	QueryHedgeOrder(ctx context.Context, venue, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error)
	LiveHedgePosition(ctx context.Context, venue string) (*cexaccount.HedgeSnapshot, error)
	WithdrawSpotToLND(ctx context.Context, rawProvider string, amountBTC float64, lndAddress, clientRequestID string) (*lnd.WithdrawFromExchangeResult, error)
	WithdrawalAlreadySent(ctx context.Context, rawProvider, clientRequestID string, amountBTC float64, address string, within time.Duration) (*cexaccount.WithdrawalStatus, error)
}

// DirectDestinationResolver resolves the on-chain address the CEX should withdraw to
// for a direct-routed DEX (bisq v1: its integrated wallet funding address), where the
// CEX funds the DEX wallet straight away with no LND hub hop. Only consulted for the
// direct route.
type DirectDestinationResolver interface {
	DirectDestination(ctx context.Context, dexSlug string) (string, error)
}

type directBalanceResolver interface {
	DirectDestinationResolver
	// DirectBalanceBTC lets the Bisq path prove that this trade's wallet funding
	// arrived before it asks Bisq to take the offer.
	DirectBalanceBTC(ctx context.Context, dexSlug, address string) (float64, error)
}

// hedgelessDEX is the venue operation subset used by the LND-funded path.
type hedgelessDEX interface {
	Take(ctx context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error)
	ResolveDeposit(ctx context.Context, exchange string, execution map[string]any) (string, string, error)
}

// hedgelessWallet is deliberately separate from dexaccount.LNDRelay so the
// existing hedgefull relay remains independently testable.
type hedgelessWallet interface {
	PayInvoice(ctx context.Context, paymentRequest string, feeLimitSat int64) (string, error)
}

type invoiceDecoder interface {
	DecodeInvoice(context.Context, string) (*lnd.DecodedInvoice, error)
}

type chainConfirmationSource interface {
	cexaccount.FundingSource
	TransactionConfirmations(ctx context.Context, txid string) (int, error)
}

type liquidityExecutor interface {
	EnsureOutbound(context.Context, string, uint, *pretrade.Report) error
	Release(context.Context, string) error
}

type capabilityStore interface {
	State(context.Context, string) (mmcapabilities.ProviderState, error)
}

type spotSizeNormalizer interface {
	NormalizeSpotSize(ctx context.Context, rawProvider, fiatCurrency string, btcAmount float64) (float64, error)
}

type spotOrderQuerier interface {
	QuerySpotOrder(ctx context.Context, rawProvider, fiatCurrency, orderID, clientOrderID string) (*cexaccount.SpotOrderResult, error)
}

type pinnedHedgeService interface {
	ActiveHedgeInstrument(ctx context.Context, venue string) string
	CheckHedgeInstrumentFor(ctx context.Context, venue, instrument string, size float64) error
	OpenHedgeInstrument(ctx context.Context, venue, instrument, side string, btcNotional, leverage float64, clientOrderID string) (*cexaccount.HedgeOpenResult, error)
	QueryHedgeOrderInstrument(ctx context.Context, venue, instrument, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error)
	LiveHedgePositionForInstrument(ctx context.Context, venue, instrument string) (*cexaccount.HedgeSnapshot, error)
}

type accountPinnedHedgeService interface {
	ResolveHedgeAccount(ctx context.Context, venue string) (*db.HedgeAccountIdentity, error)
	CheckHedgeInstrumentForAccount(ctx context.Context, venue, instrument string, size float64, account *db.HedgeAccountIdentity) error
	OpenHedgeForAccount(ctx context.Context, venue, instrument, side string, btcNotional, leverage float64, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOpenResult, error)
	QueryHedgeOrderForAccount(ctx context.Context, venue, instrument, orderID, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOrderStatus, error)
	LiveHedgePositionForAccount(ctx context.Context, venue, instrument string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeSnapshot, error)
}

func (tf *TradeFlow) resolveHedgeAccount(ctx context.Context, venue string, current *db.HedgeAccountIdentity) (*db.HedgeAccountIdentity, error) {
	if current != nil && current.IsPinned() {
		return current, nil
	}
	if strings.TrimSpace(venue) == "" {
		return nil, nil
	}
	if acctSvc, ok := tf.svc.(accountPinnedHedgeService); ok {
		return acctSvc.ResolveHedgeAccount(ctx, venue)
	}
	return nil, nil
}

func (tf *TradeFlow) resolveHedgeInstrument(ctx context.Context, venue, current string) string {
	if inst := strings.ToUpper(strings.TrimSpace(current)); inst != "" {
		return inst
	}
	if pinned, ok := tf.svc.(pinnedHedgeService); ok {
		return pinned.ActiveHedgeInstrument(ctx, venue)
	}
	return ""
}

func (tf *TradeFlow) buyHedgedSpot(ctx context.Context, order Order, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	p.HedgeVenue, p.HedgeInstrument, p.HedgeAccount = order.HedgeVenue, order.HedgeInstrument, order.HedgeAccount
	p.HedgeNotionalBTC, p.HedgeLeverage = order.HedgeNotionalBTC, order.Leverage
	if err := tf.svc.PrepareHedge(ctx, p); err != nil {
		return nil, fmt.Errorf("%w: prepare hedge: %w", cexaccount.ErrSpotNotSubmitted, err)
	}
	// Preparation and the spot connector both make remote calls. Check after
	// preparation and again once the connector is ready to post the order.
	guard := func(ctx context.Context) error {
		if !order.roboStartBefore.IsZero() {
			return tf.checkRoboStart(ctx, order)
		}
		if gate, ok := tf.store.(FirstSpendGate); ok && order.TransactionID != 0 {
			return CheckFirstSpend(ctx, gate, order)
		}
		return nil
	}
	if err := guard(ctx); err != nil {
		return nil, fmt.Errorf("%w: %w", cexaccount.ErrSpotNotSubmitted, err)
	}
	spot, err := tf.svc.MarketBuyBTC(cexaccount.WithSpotSubmissionGuard(ctx, guard), amount, p)
	if err == nil {
		err = spot.Unfilled()
	}
	return spot, err
}

func (tf *TradeFlow) checkHedgeInstrument(ctx context.Context, venue, instrument string, size float64, account *db.HedgeAccountIdentity) error {
	if acctSvc, ok := tf.svc.(accountPinnedHedgeService); ok && account != nil && account.IsPinned() {
		return acctSvc.CheckHedgeInstrumentForAccount(ctx, venue, strings.TrimSpace(instrument), size, account)
	}
	if inst := strings.TrimSpace(instrument); inst != "" {
		if pinned, ok := tf.svc.(pinnedHedgeService); ok {
			return pinned.CheckHedgeInstrumentFor(ctx, venue, inst, size)
		}
	}
	return tf.svc.CheckHedgeInstrument(ctx, venue, size)
}

func (tf *TradeFlow) openHedgeOrder(ctx context.Context, venue, instrument, side string, btcNotional, leverage float64, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOpenResult, error) {
	if acctSvc, ok := tf.svc.(accountPinnedHedgeService); ok && account != nil && account.IsPinned() {
		return acctSvc.OpenHedgeForAccount(ctx, venue, strings.TrimSpace(instrument), side, btcNotional, leverage, clientOrderID, account)
	}
	if inst := strings.TrimSpace(instrument); inst != "" {
		if pinned, ok := tf.svc.(pinnedHedgeService); ok {
			return pinned.OpenHedgeInstrument(ctx, venue, inst, side, btcNotional, leverage, clientOrderID)
		}
	}
	return tf.svc.OpenHedge(ctx, venue, side, btcNotional, leverage, clientOrderID)
}

func (tf *TradeFlow) queryHedgeOrder(ctx context.Context, venue, instrument, orderID, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOrderStatus, error) {
	if acctSvc, ok := tf.svc.(accountPinnedHedgeService); ok && account != nil && account.IsPinned() {
		return acctSvc.QueryHedgeOrderForAccount(ctx, venue, strings.TrimSpace(instrument), orderID, clientOrderID, account)
	}
	if inst := strings.TrimSpace(instrument); inst != "" {
		if pinned, ok := tf.svc.(pinnedHedgeService); ok {
			return pinned.QueryHedgeOrderInstrument(ctx, venue, inst, orderID, clientOrderID)
		}
	}
	return tf.svc.QueryHedgeOrder(ctx, venue, orderID, clientOrderID)
}

func (tf *TradeFlow) liveHedgePosition(ctx context.Context, venue, instrument string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeSnapshot, error) {
	if acctSvc, ok := tf.svc.(accountPinnedHedgeService); ok && account != nil && account.IsPinned() {
		return acctSvc.LiveHedgePositionForAccount(ctx, venue, strings.TrimSpace(instrument), account)
	}
	if inst := strings.TrimSpace(instrument); inst != "" {
		if pinned, ok := tf.svc.(pinnedHedgeService); ok {
			return pinned.LiveHedgePositionForInstrument(ctx, venue, inst)
		}
	}
	return tf.svc.LiveHedgePosition(ctx, venue)
}

type anomalyAlerter interface {
	NotifyAnomaly(ctx context.Context, exchange, tradeID, reason, detail string) error
}

// TradeFlow orchestrates the CEX trade leg of a DEX arbitrage cycle.
type TradeFlow struct {
	minProfitMinor        int64
	maxTradeBTC           float64
	tradeLimitsConfigured bool
	svc                   Service
	store                 transactionStore
	directResolver        DirectDestinationResolver
	hedgelessDEX          hedgelessDEX
	hedgelessWallet       hedgelessWallet
	chainSource           chainConfirmationSource
	capabilities          capabilityStore
	liquidity             liquidityExecutor
	robo                  *robosats.Coordinator
	roboWorkerEnabled     bool
	roboRelay             func(context.Context, *db.Transaction) error
	roboChat              func(context.Context, *db.Transaction) error
	bisqDriver            BisqStepDriver
	anomaly               anomalyAlerter
	alertMu               sync.Mutex
	alerted               map[string]struct{}
}

// WithAnomalyNotifier wires operator alerts whenever a tradeflow or recovery
// step parks a transaction in a *NeedsReview state.
func (tf *TradeFlow) WithAnomalyNotifier(a anomalyAlerter) *TradeFlow {
	tf.anomaly = a
	return tf
}

func (tf *TradeFlow) notifyNeedsReview(txID uint, venue, status, reason, detail string) {
	if tf == nil || tf.anomaly == nil || txID == 0 {
		return
	}
	key := fmt.Sprintf("%d:%s", txID, status)
	tf.alertMu.Lock()
	if tf.alerted == nil {
		tf.alerted = make(map[string]struct{})
	}
	if _, seen := tf.alerted[key]; seen {
		tf.alertMu.Unlock()
		return
	}
	tf.alerted[key] = struct{}{}
	tf.alertMu.Unlock()

	if strings.TrimSpace(venue) == "" {
		venue = "tradeflow"
	}
	alertCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tf.anomaly.NotifyAnomaly(alertCtx, venue, fmt.Sprint(txID), reason, detail); err != nil {
		slog.Warn("tradeflow: anomaly alert failed", "transaction_id", txID, "status", status, "err", err)
	}
}

// rearmAlerts lets a trade raise the given alerts again after an operator
// restarted the step they were about.
func (tf *TradeFlow) rearmAlerts(txID uint, statuses ...string) {
	tf.alertMu.Lock()
	defer tf.alertMu.Unlock()
	for _, status := range statuses {
		delete(tf.alerted, fmt.Sprintf("%d:%s", txID, status))
	}
}

// WithLiquidityExecutor wires trade-triggered submarine swaps. It is invoked
// only when the read-only pre-trade report identifies an outbound shortfall.
func (tf *TradeFlow) WithLiquidityExecutor(executor liquidityExecutor) *TradeFlow {
	tf.liquidity = executor
	return tf
}

// WithCapabilities installs the central fail-closed provider policy gate.
func (tf *TradeFlow) WithCapabilities(store capabilityStore) *TradeFlow {
	tf.capabilities = store
	return tf
}

// WithHedgelessExecution wires the DEX taker and LND wallet used by the
// double-collateral path.
func (tf *TradeFlow) WithHedgelessExecution(dex hedgelessDEX, wallet hedgelessWallet) *TradeFlow {
	tf.hedgelessDEX = dex
	tf.hedgelessWallet = wallet
	return tf
}

// WithChainConfirmationSource wires confirmation lookup for replacement
// withdrawals before a corrective refill is considered.
func (tf *TradeFlow) WithChainConfirmationSource(source chainConfirmationSource) *TradeFlow {
	tf.chainSource = source
	return tf
}

// New creates a TradeFlow backed by the given CEX service and transaction store.
// Isolated tests can omit the store. A configured store always requires offer linkage.
func New(svc Service, store transactionStore) *TradeFlow {
	return &TradeFlow{svc: svc, store: store}
}

// WithDirectDestinationResolver wires the resolver used to find the withdrawal target
// for direct-routed DEXes (bisq v1). Without it, direct-route orders fail fast.
func (tf *TradeFlow) WithDirectDestinationResolver(r DirectDestinationResolver) *TradeFlow {
	tf.directResolver = r
	return tf
}

// Run validates and dispatches a trade. Bid mode selects one of two independent
// money flows: hedgefull buys/hedges on the CEX before funding the DEX, while
// hedgeless funds from existing LND collateral and replenishes it afterward.
func (tf *TradeFlow) Run(ctx context.Context, order Order) (*Result, error) {
	return tf.run(ctx, order, false)
}

func (tf *TradeFlow) run(ctx context.Context, order Order, lockedJob bool) (*Result, error) {
	if order.BisqPlan != nil && order.BisqPlan.Version >= 2 {
		return nil, fmt.Errorf("versioned Bisq executions must use the durable step executor")
	}
	if err := validate(order); err != nil {
		return nil, err
	}

	mode := cexaccount.NormalizeTradeMode(order.TradeMode)
	order.TradeMode = mode
	if err := tf.requireCapabilities(ctx, order); err != nil {
		return nil, fmt.Errorf("tradeflow: %w", err)
	}
	if tf.store != nil && (strings.TrimSpace(order.OfferID) == "" || strings.TrimSpace(order.Dex) == "") {
		return nil, RouteProblem("offer_id and dex are required for trade execution")
	}
	// Only the locked RoboSats worker starts an already-admitted row. A
	// Started row without a receipt may already have a spot order in flight.
	if order.TransactionID > 0 {
		if tf.store == nil {
			return nil, fmt.Errorf("transaction replay requires a store")
		}
		existing, err := tf.store.GetTransaction(order.TransactionID)
		if err != nil {
			return nil, fmt.Errorf("load trade for replay: %w", err)
		}
		if !lockedJob || !matchesRoboSatsAdmission(existing, order) {
			return replayOrConflict(tf.store, order.TransactionID)
		}
	}
	switch side := strings.ToLower(strings.TrimSpace(order.MarketSide)); side {
	case "bid", "ask":
		var res *Result
		var err error
		if side == "bid" {
			if mode == cexaccount.TradeModeHedgelessDoubleCollateral {
				res, err = tf.runHedgelessBid(ctx, order)
			} else {
				res, err = tf.runBid(ctx, order)
			}
		} else {
			res, err = tf.runAsk(ctx, order)
		}
		metrics.TradeflowRuns.WithLabelValues(side, metrics.Result(err)).Inc()
		return res, err
	default:
		return nil, fmt.Errorf("tradeflow: unsupported market side %q", order.MarketSide)
	}
}

// claimExecutionKey claims the order's idempotency key for a new persisted
// execution. Resumes (TransactionID set) are guarded by the replay check in
// Run instead, and non-durable stores skip claiming. A lost race returns the
// owner's replay result or conflict, and the caller must not trade.
func (tf *TradeFlow) claimExecutionKey(ctx context.Context, order Order) (claimedKey string, replay *Result, err error) {
	if order.TransactionID != 0 || tf.store == nil {
		return "", nil, nil
	}
	if _, ok := tf.store.(idempotencyStore); !ok {
		return "", nil, nil
	}
	key := strings.TrimSpace(order.IdempotencyKey)
	if key == "" {
		return "", nil, apierror.New(CodeIdempotencyRequired,
			"This trade needs an idempotency key, and the request had none. Close the confirmation and confirm again so a fresh key is generated.").
			WithStatus(http.StatusBadRequest)
	}
	idem := tf.store.(idempotencyStore)
	existingTx, claimed, err := idem.ClaimTradeflowIdempotencyKey(ctx, key)
	if err != nil {
		return "", nil, apierror.Wrapf(fmt.Errorf("tradeflow: claim idempotency key: %w", err), CodeBookkeepingFailed,
			"The trade couldn't be recorded in the database, so nothing was traded. Try again; if it keeps failing, check the Postgres container.").WithStatus(http.StatusInternalServerError)
	}
	if claimed {
		return key, nil, nil
	}
	res, conflict := replayOrConflict(tf.store, existingTx)
	return "", res, conflict
}

// replayOrConflict resolves a lost idempotency race without trading: a
// finished owner replays its recorded result, anything else is a conflict.
func replayOrConflict(store transactionStore, txID uint) (*Result, error) {
	if txID == 0 {
		return nil, &IdempotencyConflict{Reason: "another request is admitting this trade; wait a moment and retry with the same idempotency key"}
	}
	existing, err := store.GetTransaction(txID)
	if err != nil {
		return nil, &IdempotencyConflict{TransactionID: txID, Reason: "the owning trade could not be loaded; do not retry with a fresh key"}
	}
	switch state, replay := classifyExecution(existing); state {
	case stateComplete:
		return replay, nil
	case stateOwned:
		return nil, &IdempotencyConflict{TransactionID: existing.ID, Reason: fmt.Sprintf("the owning trade is %s; reconcile it in the Transactions panel instead of retrying", existing.Status)}
	default:
		return nil, &IdempotencyConflict{TransactionID: existing.ID, Reason: "the owning trade is still starting; retry with the same idempotency key"}
	}
}

// bindExecution admits the Started row to its key and quote. Both bindings
// happen before any financial step; the caller parks the row when this fails.
func (tf *TradeFlow) bindExecution(ctx context.Context, key string, txID uint, quoteID string) error {
	if key == "" || txID == 0 {
		return nil
	}
	idem, ok := tf.store.(idempotencyStore)
	if !ok {
		return nil
	}
	if err := idem.BindTradeflowIdempotencyKey(ctx, key, txID, quoteID); err != nil {
		return fmt.Errorf("bind tradeflow idempotency key: %w", err)
	}
	if strings.TrimSpace(quoteID) == "" {
		return nil
	}
	binder, ok := tf.store.(quoteBinder)
	if !ok {
		return nil
	}
	if err := binder.BindExecutionQuote(ctx, quoteID, txID); err != nil {
		return fmt.Errorf("bind execution quote: %w", err)
	}
	return nil
}

// releaseExecutionKey drops a claimed-but-unbound key after an admission
// failure that ran before any financial step, so the same key stays reusable.
func (tf *TradeFlow) releaseExecutionKey(ctx context.Context, key string) {
	if key == "" {
		return
	}
	if idem, ok := tf.store.(idempotencyStore); ok {
		_ = idem.ReleaseTradeflowIdempotencyKey(context.WithoutCancel(ctx), key)
	}
}

func (tf *TradeFlow) requireCapabilities(ctx context.Context, order Order) error {
	if strings.EqualFold(strings.TrimSpace(order.Dex), "mostro") {
		checker, ok := tf.hedgelessDEX.(interface {
			CheckMostro(context.Context, dexaccount.OfferInput) error
		})
		if !ok {
			return fmt.Errorf("mostro preflight is not configured")
		}
		var quote struct {
			Node     string `json:"venue_node_pubkey"`
			Event    string `json:"source_event_id"`
			Protocol int    `json:"protocol_version"`
		}
		if err := json.Unmarshal(order.SelectedOffer, &quote); err != nil {
			return fmt.Errorf("mostro signed quote is required")
		}
		method := order.PaymentMethod
		if method == "" && len(order.PaymentMethods) == 1 {
			method = order.PaymentMethods[0]
		}
		if err := checker.CheckMostro(ctx, dexaccount.OfferInput{OfferID: order.OfferID, FiatAmount: order.FiatAmount, FiatCurrency: order.FiatCurrency, PaymentMethod: method, VenueNodePubKey: quote.Node, SourceEventID: quote.Event, ProtocolVersion: quote.Protocol, MaxPaymentSat: int64(math.Round((order.RequiredBTCLiquidity - order.SecurityDepositBTC) * 1e8)), MaxBondSat: int64(math.Round(order.SecurityDepositBTC * 1e8)), RoutingFeeSat: order.RoutingFeeAllowanceSat}); err != nil {
			return err
		}
	}
	if strings.EqualFold(strings.TrimSpace(order.Dex), "robosats") {
		checker, ok := tf.hedgelessDEX.(interface {
			CheckRoboSats(context.Context, dexaccount.OfferInput) error
		})
		if !ok {
			return fmt.Errorf("RoboSats preflight is not configured")
		}
		id := order.TransactionID
		in := robosatsOfferInput(order, id)
		if strings.TrimSpace(in.CoordinatorID) == "" {
			return fmt.Errorf("RoboSats coordinator identity is required; refresh the offer from source")
		}
		if err := checker.CheckRoboSats(ctx, in); err != nil {
			return err
		}
	}

	if tf.capabilities == nil {
		// Capability enforcement is an injected boundary so isolated unit tests and
		// recovery-only tools do not need a database. Production wiring always sets it.
		return nil
	}
	spot, err := tf.capabilities.State(ctx, order.Provider)
	if err != nil {
		return fmt.Errorf("load spot capability policy: %w", err)
	}
	if err := mmcapabilities.RequireSpot(spot); err != nil {
		return err
	}
	if cexaccount.NormalizeTradeMode(order.TradeMode) == cexaccount.TradeModeHedgelessDoubleCollateral {
		return nil
	}
	provider, ok := mmcapabilities.ProviderForHedgeVenue(order.HedgeVenue)
	if !ok {
		return fmt.Errorf("unknown hedge venue %q", order.HedgeVenue)
	}
	hedge, err := tf.capabilities.State(ctx, provider.ID)
	if err != nil {
		return fmt.Errorf("load hedge capability policy: %w", err)
	}
	return mmcapabilities.RequireHedge(hedge)
}

// A submission receipt or an incomplete poll cannot establish the amount
// available to hedge and withdraw. Use the same rule after a restart.
func confirmedSpotFill(spot *cexaccount.SpotOrderResult) bool {
	if spot == nil || strings.TrimSpace(spot.OrderID) == "" || spot.Execution == nil || spot.Execution.PollIncomplete {
		return false
	}
	if filled := spot.Execution.FilledBTC; filled <= 0 || math.IsNaN(filled) || math.IsInf(filled, 0) {
		return false
	}
	return strings.EqualFold(spotFillStatus(spot), "filled") && (spot.RequestedBTC == 0 || sameBTC(spot.Execution.FilledBTC, spot.RequestedBTC))
}

func spotFillStatus(spot *cexaccount.SpotOrderResult) string {
	if status := strings.TrimSpace(spot.Execution.OrderStatus); status != "" {
		return status
	}
	return strings.TrimSpace(spot.Status)
}

// Compare BTC at satoshi precision. Ignore floating point noise, never an
// exchange lot, partial fill, or fee reserve.
func sameBTC(a, b float64) bool {
	return a > 0 && b > 0 && math.Abs(a-b) < 0.5e-8
}

func spotMatchesOrder(spot *cexaccount.SpotOrderResult, requested float64) bool {
	return confirmedSpotFill(spot) && sameBTC(spot.Execution.FilledBTC, requested)
}

// spotClientOrderID derives the deterministic idempotency key for a persisted
// hedgefull spot market buy so ambiguous timeouts can be reconciled by id.
func spotClientOrderID(txID uint) string {
	return fmt.Sprintf("tf-%d-s1", txID)
}

// refillSpotClientOrderID derives the deterministic idempotency key for a
// hedgeless replacement spot market buy.
func refillSpotClientOrderID(txID uint, attempt int) string {
	return fmt.Sprintf("rf-%d-s%d", txID, attempt)
}

func quotedReferencePrice(order Order) float64 {
	if order.ResolvedRoute == nil {
		return 0
	}
	return order.ResolvedRoute.CostInputs.ReferencePrice
}

// spotFeeReserveBTC computes the extra BTC to gross up a Binance spot market
// buy when Binance deducts taker commission in the received base asset (BTC)
// rather than BNB/fiat. It returns 0 unless the order carries an explicit
// Binance quote with SpotTakerFeeBTC > 0, so unbudgeted BTC commissions always
// stay fail-closed.
func spotFeeReserveBTC(order Order, netRequiredBTC float64) float64 {
	if !strings.EqualFold(strings.TrimSpace(order.Provider), "binance") || order.ResolvedRoute == nil {
		return 0
	}
	feeBTC := order.ResolvedRoute.CostInputs.SpotTakerFeeBTC
	if feeBTC <= 0 || order.BTCAmount <= 0 || netRequiredBTC <= 0 {
		return 0
	}
	rate := quotedSpotFeeRate(order)
	if rate <= 0 || rate >= 0.1 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0
	}
	reserve := netRequiredBTC * rate / (1.0 - rate)
	return math.Ceil(reserve*1e8) / 1e8
}

// Keep the pre-buy withdrawal check and the receipt check on the same
// commission ceiling, including the existing one-satoshi tolerance.
func maxSpotCommissionBTC(order Order, gross float64) float64 {
	if reserve := spotFeeReserveBTC(order, gross); reserve > 0 {
		return reserve + 1e-8
	}
	return 0
}

func (tf *TradeFlow) checkSpotSize(ctx context.Context, order Order, gross float64) error {
	if tf.tradeLimitsConfigured {
		if !positiveFinite(tf.maxTradeBTC) {
			return fmt.Errorf("trade exposure limit MAX_TRADE_BTC is invalid; spot purchase blocked")
		}
		if !(gross <= tf.maxTradeBTC) {
			return fmt.Errorf("normalized spot purchase %.8f BTC exceeds trade limit %.8f BTC", gross, tf.maxTradeBTC)
		}
	} else if tf.maxTradeBTC > 0 && !(gross <= tf.maxTradeBTC) {
		return fmt.Errorf("normalized spot purchase %.8f BTC exceeds trade limit %.8f BTC", gross, tf.maxTradeBTC)
	}
	if err := tf.svc.CheckSpotSize(gross); err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(order.Provider), "binance") {
		return tf.svc.CheckBinanceWithdrawal(ctx, gross, maxSpotCommissionBTC(order, gross), order.CEXWithdrawalFeeBTC)
	}
	return nil
}

// spotWithdrawal derives spendable BTC from the exchange receipt. Unbudgeted
// BTC commissions park the trade so confirmed escrow is never underfunded;
// when a Binance order was explicitly grossed up for its quoted BTC spot fee
// (spotFeeReserveBTC > 0), BTC commission up to that budgeted reserve is
// netted out before withdrawal.
func spotWithdrawal(spot *cexaccount.SpotOrderResult, order Order) (float64, error) {
	if !confirmedSpotFill(spot) {
		return 0, fmt.Errorf("missing final spot fill")
	}
	for _, fee := range spot.Execution.Fees {
		if fee.Amount < 0 || math.IsNaN(fee.Amount) || math.IsInf(fee.Amount, 0) || (fee.Amount > 0 && strings.TrimSpace(fee.Asset) == "") {
			return 0, fmt.Errorf("invalid spot commission")
		}
	}
	if err := validateSpotCost(order, spot); err != nil {
		return 0, err
	}
	gross := spot.Execution.FilledBTC
	btcCommission := spot.FeeInCurrency("BTC")
	net := gross - btcCommission
	if btcCommission > 0 {
		if btcCommission > maxSpotCommissionBTC(order, gross) {
			return 0, fmt.Errorf("BTC commission leaves %.8f BTC from %.8f BTC. Reconcile the shortfall before continuing", net, gross)
		}
	}
	if strings.EqualFold(order.Provider, "coinbase") {
		net -= order.CEXWithdrawalFeeBTC
	}
	if net <= 0 {
		return 0, fmt.Errorf("spot fill does not cover the withdrawal reserve")
	}
	return net, nil
}

// runBid executes the bid-side cycle: pre-trade checks → spot buy → hedge → withdraw.
// Each irreversible step is persisted immediately after it completes, so a partial
// cycle is recoverable from the database rather than only existing in this request.
func (tf *TradeFlow) runBid(ctx context.Context, order Order) (*Result, error) {
	slog.Info("tradeflow: starting bid-side cycle",
		"provider", order.Provider,
		"btc_amount", order.BTCAmount,
		"fiat_currency", order.FiatCurrency,
		"hedge_venue", order.HedgeVenue,
	)

	// The route decides where the CEX withdraws to: direct DEXes (bisq v1) fund their
	// own wallet, hub/swap DEXes fund our LND hub.
	marketSide := normalizeMarketSide(order.MarketSide)
	settlement, err := settlementFor(order)
	if err != nil {
		return nil, err
	}

	persist := tf.store != nil

	// Claim the idempotency key before the read-only pre-trade checks so a
	// retried key replays (or conflicts) without depending on live balances.
	// The claim is released unless the Started row below binds it.
	var claimedKey string
	keyBound := false
	if persist {
		var replay *Result
		var cerr error
		claimedKey, replay, cerr = tf.claimExecutionKey(ctx, order)
		if cerr != nil || replay != nil {
			return replay, cerr
		}
		if claimedKey != "" {
			defer func() {
				if !keyBound {
					tf.releaseExecutionKey(ctx, claimedKey)
				}
			}()
		}
	}

	unlock, err := BeginTrade(ctx, tf.store, order)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx, err = tf.bindSpot(ctx, &order)
	if err != nil {
		return nil, err
	}
	// Pin the active futures contract and exchange account identity once at
	// trade start so pre-trade checks, margin checks, flat baseline, hedge open,
	// fill confirmation, recovery, and settlement all target the exact same
	// instrument and exchange account even if credentials or policy change mid-trade.
	order.HedgeInstrument = tf.resolveHedgeInstrument(ctx, order.HedgeVenue, order.HedgeInstrument)
	order.HedgeAccount, err = tf.resolveHedgeAccount(ctx, order.HedgeVenue, order.HedgeAccount)
	if err != nil {
		return nil, err
	}
	if err := tf.checkHedgeInstrument(ctx, order.HedgeVenue, order.HedgeInstrument, order.HedgeNotionalBTC, order.HedgeAccount); err != nil {
		return nil, err
	}
	preTrade := pretrade.Params{
		Provider:                 order.Provider,
		FiatCurrency:             order.FiatCurrency,
		RequiredCapital:          order.RequiredCapital,
		RequiredBTCLiquidity:     order.RequiredBTCLiquidity,
		PaymentMethod:            order.PaymentMethod,
		PaymentMethods:           order.PaymentMethods,
		Dex:                      order.Dex,
		MarketSide:               marketSide,
		Settlement:               order.ResolvedRouteSettlement(),
		TradeMode:                order.TradeMode,
		HedgeVenue:               order.HedgeVenue,
		HedgeInstrument:          order.HedgeInstrument,
		HedgeAccount:             order.HedgeAccount,
		RoutingFeeAllowanceSat:   routingFeeLimit(order),
		LightningLiquiditySource: order.LightningLiquiditySource,
		QuotedReferencePrice:     quotedReferencePrice(order),
		HedgeNotionalBTC:         order.HedgeNotionalBTC,
		HedgeLeverage:            order.Leverage,
	}

	// Step 1: pre-trade checks (read-only; result logged for observability).
	report, err := tf.svc.PreTradeCheck(ctx, preTrade)
	if err != nil {
		return nil, apierror.Wrapf(fmt.Errorf("tradeflow: pre-trade check error: %w", err), CodePreTradeFailed,
			"The pre-trade checks couldn't run, so nothing was traded: %s", explain(err)).WithStatus(http.StatusBadGateway)
	}
	if ok, failed := preTradePassed(report, settlement); !ok {
		return nil, apierror.Newf(CodePreTradeFailed,
			"The pre-trade checks failed, so nothing was traded: %s. Fix these and confirm again.", strings.TrimSuffix(strings.Join(failed, "; "), ".")).WithStatus(http.StatusConflict)
	}
	// If the caller did not explicitly pick a payment method, the pre-trade check
	// resolved the highest-priority linked+active catalog entry. Persist that name so
	// chat-venue DEXes can pick the correct template later.
	if strings.TrimSpace(order.PaymentMethod) == "" && strings.TrimSpace(report.ResolvedPaymentMethod) != "" {
		order.PaymentMethod = report.ResolvedPaymentMethod
		preTrade.PaymentMethod = report.ResolvedPaymentMethod
	}

	if err := tf.pinFiatAccount(ctx, &order); err != nil {
		return nil, err
	}
	// target is the address the CEX withdrawal is sent to.
	target, err := tf.resolveWithdrawTarget(ctx, order, settlement, report)
	if err != nil {
		return nil, err
	}
	slog.Info("tradeflow: pre-trade checks passed",
		"provider", order.Provider,
		"route_method", settlement,
		"withdraw_target", target,
	)

	spotAmountBTC, err := tf.plannedSpot(ctx, order, report)
	if err != nil {
		return nil, err
	}
	preTrade.SpotBudget, err = spotBudget(order, spotAmountBTC)
	if err != nil {
		return nil, err
	}
	// Preview live ask/lot/withdrawal limits BEFORE creating a persistent row
	// so a pre-submission price move or rule rejection fails cleanly without
	// leaving an incomplete Started row that blocks all new trades.
	if err := tf.svc.PreviewSpotBuy(ctx, spotAmountBTC, preTrade); err != nil {
		return nil, spotBuyFailed(order.Provider, fmt.Errorf("tradeflow: spot preview failed: %w", err), err)
	}
	if err := tf.checkRoboStart(ctx, order); err != nil {
		return nil, err
	}
	var txID uint
	if persist {
		budget := preTrade.SpotBudget
		budget.QuantityBTC = spotAmountBTC
		order.PlannedSpot = &budget
		txID, err = createTradeflowRow(tf.store, order, target, settlement)
		if err != nil {
			return nil, apierror.Wrap(fmt.Errorf("tradeflow: persist tradeflow start: %w", err), CodeBookkeepingFailed,
				"The trade couldn't be recorded in the database, so nothing was traded. Try again; if it keeps failing, check the Postgres container.").WithStatus(http.StatusInternalServerError)
		}
		if claimedKey != "" {
			if err := tf.bindExecution(ctx, claimedKey, txID, order.QuoteID); err != nil {
				// No funds have moved yet: mark complete so a pre-financial
				// binding failure (e.g. quote expired during PreTradeCheck)
				// does not wedge counts.Active and block all future trades.
				_ = mutateRow(tf.store, txID, func(t *db.Transaction) {
					t.SetStatus(db.StatusCexTradeflowNeedsReview, err.Error())
					t.TransactionComplete = true
				})
				tf.notifyNeedsReview(txID, order.Dex, string(db.StatusCexTradeflowNeedsReview), "Tradeflow execution binding failed", err.Error())
				return nil, &IdempotencyConflict{TransactionID: txID, Reason: err.Error()}
			}
			keyBound = true
		}
		preTrade.SpotClientOrderID = spotClientOrderID(txID)
		slog.Info("tradeflow: transaction row created", "transaction_id", txID, "status", "CexTradeflowStarted")
	}

	// Detach irreversible exchange legs from the inbound HTTP request context so
	// a browser disconnect or reverse-proxy timeout cannot cancel hedging right
	// after MarketBuyBTC fills.
	execCtx, cancelExec := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancelExec()

	if err := tf.checkRoboStart(ctx, order); err != nil {
		return nil, err
	}
	spotStart := time.Now()
	// The guard needs the persisted ID. Keep order.TransactionID unchanged
	// so the caller still owns cleanup of a newly created admission.
	spotOrder := order
	spotOrder.TransactionID = txID
	spot, err := tf.buyHedgedSpot(execCtx, spotOrder, spotAmountBTC, preTrade)
	metrics.OrderDuration.WithLabelValues(order.Provider, "spot").Observe(time.Since(spotStart).Seconds())
	metrics.OrdersPlaced.WithLabelValues(order.Provider, "spot", metrics.Result(err)).Inc()
	if err != nil {
		if persist && order.TransactionID == 0 && errors.Is(err, cexaccount.ErrNothingBought) {
			if saveErr := retireUnspentRow(tf.store, txID, err); saveErr != nil {
				return nil, errors.Join(err, saveErr)
			}
		}
		return nil, spotBuyFailed(order.Provider, fmt.Errorf("tradeflow: spot buy failed: %w", err), err)
	}
	if !terminalSpotFill(spot, spotAmountBTC) {
		if persist {
			if err := parkUnconfirmedSpot(tf.store, txID, spot); err != nil {
				return nil, apierror.Wrap(err, CodeBookkeepingFailed, "The spot order is unconfirmed and its receipt could not be saved. Reconcile it on the exchange before continuing.").WithStatus(http.StatusInternalServerError).WithLeg(LegSpot)
			}
			tf.notifyNeedsReview(txID, order.Provider, string(db.StatusCexTradeflowNeedsReview), "Spot buy unconfirmed — manual review required", fmt.Sprintf("spot order on %s has no confirmed final fill matching %.8f BTC", order.Provider, spotAmountBTC))
		}
		return nil, apierror.Newf(CodeNeedsReconcile,
			"The spot buy on %s has no confirmed final fill matching the requested amount. Check the order on the exchange and reconcile it in the Transactions panel before retrying.", order.Provider).
			WithStatus(http.StatusBadGateway).WithLeg(LegSpot)
	}
	filledBTC := spot.Execution.FilledBTC
	slog.Info("tradeflow: spot buy submitted",
		"order_id", spot.OrderID,
		"status", spot.Status,
		"filled_btc", filledBTC,
	)
	if persist {
		if err := recordSpotBuy(tf.store, txID, spot, filledBTC); err != nil {
			return nil, apierror.Wrapf(fmt.Errorf("tradeflow: persist spot buy (order_id=%s): %w", spot.OrderID, err), CodeBookkeepingFailed,
				"The spot buy on %s went through (order %s), but saving it to the database failed, so the trade was stopped there. Don't retry: the BTC is on %s; record the order in the Transactions panel and check the Postgres container.", order.Provider, spot.OrderID, order.Provider).
				WithStatus(http.StatusInternalServerError).WithLeg(LegSpot)
		}
	}
	withdrawAmountBTC, err := checkSpotFill(spot, order, spotAmountBTC)
	if err != nil {
		// The BTC is ours even though the trade cannot continue with it.
		detail, saveErr := tf.hedgeFillForReview(execCtx, order, txID, spot, spotAmountBTC, err)
		if saveErr != nil {
			return nil, apierror.Wrap(fmt.Errorf("tradeflow: persist review: %w", saveErr), CodeBookkeepingFailed,
				detail+". Saving this to the database failed. Reconcile the exchange before continuing.").WithStatus(http.StatusInternalServerError).WithLeg(LegSpot)
		}
		return nil, apierror.New(CodeNeedsReconcile, detail).WithStatus(http.StatusBadGateway).WithLeg(LegSpot)
	}
	// Step 3: open hedge with a guarded retry. From here on the spot is filled, so a
	// hard failure means we hold unhedged BTC — recorded as HedgeFailedNeedsReview.
	// The transaction id seeds durable per-attempt client order ids (0 when the
	// flow runs unpersisted, in which case attempt keys are ephemeral).
	hedge, err := tf.openHedgeWithRetry(execCtx, order, txID)
	if err != nil {
		metrics.HedgeFailures.WithLabelValues(order.HedgeVenue).Inc()
		if persist {
			if perr := markHedgeFailed(tf.store, txID, spot, err); perr != nil {
				slog.Error("tradeflow: failed to persist HedgeFailedNeedsReview", "transaction_id", txID, "err", perr)
			}
			tf.notifyNeedsReview(txID, order.HedgeVenue, string(db.StatusHedgeFailedNeedsReview), "CRITICAL: Hedge failed after spot buy — unhedged BTC", fmt.Sprintf("spot order %s filled %.8f BTC on %s; hedge on %s failed: %v", spot.OrderID, filledBTC, order.Provider, order.HedgeVenue, err))
		}
		slog.Error("tradeflow: HEDGE FAILED after spot fill — account holds unhedged BTC, manual review required",
			"transaction_id", txID,
			"spot_order_id", spot.OrderID,
			"filled_btc", filledBTC,
			"hedge_venue", order.HedgeVenue,
			"err", err,
		)
		return nil, apierror.Wrapf(fmt.Errorf("tradeflow: hedge open failed (spot filled, order_id=%s, needs review): %w", spot.OrderID, err), CodeHedgeFailed,
			"Opening the hedge on %s failed after the spot buy filled (order %s), so %.8f BTC is now unhedged. Check the exchange order and position before taking any action in the Transactions panel. Reason: %s", order.HedgeVenue, spot.OrderID, filledBTC, explain(err)).
			WithStatus(http.StatusBadGateway).WithLeg(LegHedge)
	}
	slog.Info("tradeflow: hedge opened",
		"venue", hedge.Venue,
		"order_id", hedge.OrderID,
		"status", hedge.Status,
	)
	if persist {
		if err := recordHedge(tf.store, txID, order, spot, hedge); err != nil {
			return nil, apierror.Wrapf(fmt.Errorf("tradeflow: persist hedge: %w", err), CodeBookkeepingFailed,
				"The hedge on %s was opened (order %s), but saving it to the database failed, so the withdrawal was not started. Don't retry: record the trade in the Transactions panel and check the Postgres container.", hedge.Venue, hedge.OrderID).
				WithStatus(http.StatusInternalServerError).WithLeg(LegHedge)
		}
	}

	// Step 4: withdraw the net filled BTC to the LND address resolved during pre-trade
	// checks. The client request id supports recovery on venues that store it.
	clientReqID := ""
	if txID > 0 {
		clientReqID = fmt.Sprintf("tradeflow-%d", txID)
	}
	wdStart := time.Now()
	wd, err := tf.svc.WithdrawSpotToLND(execCtx, order.Provider, withdrawAmountBTC, target, clientReqID)
	if err == nil && (wd == nil || strings.TrimSpace(wd.WithdrawalID) == "") {
		err = fmt.Errorf("missing withdrawal receipt")
	}
	metrics.OrderDuration.WithLabelValues(order.Provider, "withdrawal").Observe(time.Since(wdStart).Seconds())
	metrics.OrdersPlaced.WithLabelValues(order.Provider, "withdrawal", metrics.Result(err)).Inc()
	if err != nil {
		return nil, apierror.Wrapf(fmt.Errorf("tradeflow: withdrawal failed (spot order_id=%s, hedge open): %w", spot.OrderID, err), CodeWithdrawalFailed,
			"Withdrawing %.8f BTC from %s to the Lightning node failed after the spot buy (order %s) and the hedge went through. Check withdrawal history on %s and reconcile the trade before any new transfer. Reason: %s", withdrawAmountBTC, order.Provider, spot.OrderID, order.Provider, explain(err)).
			WithStatus(http.StatusBadGateway).WithLeg(LegWithdrawal)
	}
	slog.Info("tradeflow: withdrawal initiated",
		"withdrawal_id", wd.WithdrawalID,
		"wallet_address", wd.WalletAddress,
		"amount_btc", withdrawAmountBTC,
	)

	result := &Result{
		SpotBuy:   spot,
		Hedge:     hedge,
		TradeMode: cexaccount.TradeModeHedgefullSingleCollateral,
		Withdrawal: &WithdrawalResult{
			Provider:        order.Provider,
			WithdrawalID:    wd.WithdrawalID,
			ClientRequestID: wd.ClientRequestID,
			WalletAddress:   wd.WalletAddress,
			AmountBTC:       withdrawAmountBTC,
			CexStatus:       "submitted",
		},
		TransactionID: txID,
	}

	if persist {
		if err := recordWithdrawal(tf.store, txID, order, spot, hedge, result, target, settlement); err != nil {
			return nil, apierror.Wrapf(fmt.Errorf("tradeflow: persist withdrawal: %w", err), CodeBookkeepingFailed,
				"The withdrawal from %s was submitted (ID %s), but saving it to the database failed. Don't retry: record the trade in the Transactions panel and check the Postgres container.", order.Provider, wd.WithdrawalID).
				WithStatus(http.StatusInternalServerError).WithLeg(LegWithdrawal)
		}
	}

	return result, nil
}

// ResolvedRouteSettlement returns the immutable Unified API settlement method.
// Empty is reserved for the legacy compatibility path.
func (o Order) ResolvedRouteSettlement() string {
	if o.ResolvedRoute == nil {
		return ""
	}
	return o.ResolvedRoute.Settlement
}

// resolvedMethod converts the already-selected Unified API method into the
// controller's execution enum. It intentionally does not inspect the DEX.
func settlementFor(order Order) (string, error) {
	if order.ResolvedRoute == nil || !order.ResolvedRoute.ValidForExecution() {
		return "", fmt.Errorf("tradeflow: resolved_route is required")
	}
	return order.ResolvedRoute.Settlement, nil
}

func normalizeMarketSide(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "ask") {
		return "ask"
	}
	return "bid"
}

// preTradePassed reports whether the pre-trade checks allow the trade to proceed,
// returning the messages of any blocking failures. The "whitelist" check verifies that
// an LND hub address is whitelisted at the CEX — only relevant for hub/swap routes; the
// direct route withdraws to the bisq wallet instead, so its failure is not blocking.
func preTradePassed(report *pretrade.Report, settlement string) (bool, []string) {
	var failed []string
	for _, chk := range report.Checks {
		if !chk.Blocking() {
			continue
		}
		if settlement == "onchain_direct" && chk.Name == "whitelist" {
			continue
		}
		failed = append(failed, chk.Message)
	}
	return len(failed) == 0, failed
}

// resolveWithdrawTarget returns the address the CEX withdrawal is sent to: the bisq
// wallet's funding address for the direct route, or the whitelisted LND hub address for
// the hub/swap routes.
func (tf *TradeFlow) resolveWithdrawTarget(ctx context.Context, order Order, settlement string, report *pretrade.Report) (string, error) {
	if settlement == "onchain_direct" {
		if order.BisqPlan != nil && strings.TrimSpace(order.BisqPlan.FundingAddress) != "" {
			return strings.TrimSpace(order.BisqPlan.FundingAddress), nil
		}
		if tf.directResolver == nil {
			return "", fmt.Errorf("tradeflow: direct route (%s) requires a DEX wallet resolver, none configured", order.Dex)
		}
		addr, err := tf.directResolver.DirectDestination(ctx, order.Dex)
		if err != nil {
			return "", fmt.Errorf("tradeflow: resolve direct destination for %s: %w", order.Dex, err)
		}
		if strings.TrimSpace(addr) == "" {
			return "", fmt.Errorf("tradeflow: direct route resolved an empty destination address for %s", order.Dex)
		}
		return strings.TrimSpace(addr), nil
	}

	addr := strings.TrimSpace(report.LNDWithdrawAddress)
	if addr == "" {
		return "", fmt.Errorf("tradeflow: pre-trade checks passed but no LND withdrawal address was resolved")
	}
	return addr, nil
}

// openHedgeWithRetry opens the hedge, retrying only on proven non-placement.
//
// Every attempt carries a per-trade client order id, logged durably before the
// order is sent. When a placement errors, the attempt is reconciled by querying
// that id back: a timed-out-but-accepted order is attributed to this trade (no
// duplicate placement), and a retry goes out with a fresh id only after the
// venue proves the previous attempt never landed AND a clean live read shows no
// unexplained delta. Any ambiguity — unreadable baseline, failed order or
// position query, unconfirmed fill — parks the trade for review: auto-retry and
// auto-advance are both blocked. Aggregate position size alone never proves a
// fill, because the instrument is shared with other trades.
func (tf *TradeFlow) openHedgeWithRetry(ctx context.Context, order Order, txID uint) (*cexaccount.HedgeOpenResult, error) {
	side := strings.ToLower(strings.TrimSpace(order.HedgeSide))
	persistAttempts := tf.store != nil && txID > 0

	// A previous attempt may already have filled. Never allocate a fresh
	// placement ID on restart, even if the caller loaded an older row.
	const startAttempt = 1
	if persistAttempts {
		logged, err := tf.store.GetTransaction(txID)
		if err != nil {
			return nil, fmt.Errorf("read prior hedge attempts: %w", err)
		}
		meta, err := db.ParseDexOfferCreation(logged.DexOfferCreation)
		if err != nil {
			return nil, fmt.Errorf("read hedge metadata: %w", err)
		}
		if len(meta.HedgeAttempts) != 0 {
			return nil, fmt.Errorf("previous hedge attempts require reconciliation")
		}
	}
	ephemeralBase := ""
	if !persistAttempts {
		ephemeralBase = ephemeralHedgeBase()
	}
	clientIDFor := func(attempt int) string {
		if persistAttempts {
			return hedgeClientOrderID(txID, attempt)
		}
		return fmt.Sprintf("%s-%d", ephemeralBase, attempt)
	}

	// Pin the instrument and account identity if the caller didn't already resolve them.
	order.HedgeInstrument = tf.resolveHedgeInstrument(ctx, order.HedgeVenue, order.HedgeInstrument)
	if order.HedgeAccount == nil || !order.HedgeAccount.IsPinned() {
		resolvedAcct, acctErr := tf.resolveHedgeAccount(ctx, order.HedgeVenue, order.HedgeAccount)
		if acctErr != nil {
			return nil, fmt.Errorf("hedge account identity unknown on %s (%v); parked for review without placing", order.HedgeVenue, acctErr)
		}
		order.HedgeAccount = resolvedAcct
	}

	// Baseline: how much is already open on the expected side before we try. A
	// fresh trade is normally flat, but this also tolerates pre-existing
	// positions. An unreadable baseline parks immediately: every later delta
	// check would be meaningless, so no order may be placed.
	baseline, err := tf.flatHedgeBaseline(ctx, order.HedgeVenue, order.HedgeInstrument, order.HedgeAccount)
	if err != nil {
		return nil, fmt.Errorf("hedge baseline unknown on %s (%v); parked for review without placing", order.HedgeVenue, err)
	}

	if isRoboOrder(order) {
		// A single attempt by policy: the durable worker parks an ambiguous
		// outcome instead of retrying. A proven fill is still attributed so a
		// timed-out-but-accepted order does not orphan the trade.
		return tf.openRoboHedge(ctx, order, side, baseline, clientIDFor(startAttempt), startAttempt, persistAttempts, txID)
	}

	var lastErr error
	for i := 0; i < hedgeMaxAttempts; i++ {
		attempt := startAttempt + i
		clientID := clientIDFor(attempt)
		if persistAttempts {
			if err := recordHedgeAttempt(tf.store, txID, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: order.HedgeVenue, Instrument: order.HedgeInstrument, Account: order.HedgeAccount, SizeBTC: order.HedgeNotionalBTC}); err != nil {
				return nil, fmt.Errorf("hedge attempt %d not logged (client_order_id=%s): %v; parked without placing", attempt, clientID, err)
			}
		}
		attemptStart := time.Now()
		hedge, err := tf.openHedgeOrder(ctx, order.HedgeVenue, order.HedgeInstrument, order.HedgeSide, order.HedgeNotionalBTC, order.Leverage, clientID, order.HedgeAccount)
		metrics.OrderDuration.WithLabelValues(order.HedgeVenue, "hedge").Observe(time.Since(attemptStart).Seconds())
		metrics.OrdersPlaced.WithLabelValues(order.HedgeVenue, "hedge", metrics.Result(err)).Inc()
		if err == nil {
			if hedge == nil || strings.TrimSpace(hedge.OrderID) == "" {
				// No receipt: did an order leave the venue? Unknown — park, never
				// retry. RecoverHedge reconciles the logged client id later.
				return nil, fmt.Errorf("hedge attempt %d returned no order id on %s (client_order_id=%s); parked for review", attempt, order.HedgeVenue, clientID)
			}
			if strings.TrimSpace(hedge.Instrument) != "" {
				order.HedgeInstrument = hedge.Instrument
			}
			if hedge.Account != nil && hedge.Account.IsPinned() {
				order.HedgeAccount = hedge.Account
			} else if order.HedgeAccount != nil && order.HedgeAccount.IsPinned() {
				hedge.Account = order.HedgeAccount
			}
			tf.attachHedgeOrderID(txID, persistAttempts, attempt, clientID, order.HedgeVenue, order.HedgeInstrument, order.HedgeAccount, hedge.OrderID)
			// An order id exists, so the position may open at any moment:
			// confirm THIS order's fill, and park on anything but proof — a
			// retry here could double the hedge.
			if cerr := tf.confirmHedgeFill(ctx, order, side, baseline, clientID, hedge); cerr != nil {
				return nil, cerr
			}
			return hedge, nil
		}
		lastErr = err
		slog.Warn("tradeflow: hedge attempt failed",
			"attempt", attempt,
			"venue", order.HedgeVenue,
			"instrument", order.HedgeInstrument,
			"client_order_id", clientID,
			"err", err,
		)

		// The error may hide an accepted order. Reconcile by id before deciding:
		// attribute a proven fill, retry a proven absence, park anything else.
		outcome := tf.reconcileHedgeError(ctx, order, side, baseline, clientID, err)
		if outcome.hedge != nil {
			outcome.hedge.SubmittedAt = attemptStart.UTC().Format(time.RFC3339Nano)
			inst := outcome.hedge.Instrument
			if strings.TrimSpace(inst) == "" {
				inst = order.HedgeInstrument
			}
			if outcome.hedge.Account == nil && order.HedgeAccount != nil && order.HedgeAccount.IsPinned() {
				outcome.hedge.Account = order.HedgeAccount
			}
			tf.attachHedgeOrderID(txID, persistAttempts, attempt, clientID, order.HedgeVenue, inst, outcome.hedge.Account, outcome.hedge.OrderID)
			return outcome.hedge, nil
		}
		if !outcome.retry {
			return nil, outcome.park
		}
		baseline = outcome.baseline

		if i+1 < hedgeMaxAttempts {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(hedgeRetryDelay):
			}
		}
	}
	return nil, fmt.Errorf("hedge open failed after %d attempts: %w", hedgeMaxAttempts, lastErr)
}

// openRoboHedge places the single-attempt RoboSats hedge. Errors never retry,
// but a timed-out-but-accepted order is still attributed by id when the venue
// proves this trade's fill.
func (tf *TradeFlow) openRoboHedge(ctx context.Context, order Order, side string, baseline float64, clientID string, attempt int, persistAttempts bool, txID uint) (*cexaccount.HedgeOpenResult, error) {
	if persistAttempts {
		if err := recordHedgeAttempt(tf.store, txID, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: order.HedgeVenue, Instrument: order.HedgeInstrument, Account: order.HedgeAccount, SizeBTC: order.HedgeNotionalBTC}); err != nil {
			return nil, fmt.Errorf("RoboSats hedge attempt not logged (client_order_id=%s): %v; parked without placing", clientID, err)
		}
	}
	hedge, err := tf.openHedgeOrder(ctx, order.HedgeVenue, order.HedgeInstrument, order.HedgeSide, order.HedgeNotionalBTC, order.Leverage, clientID, order.HedgeAccount)
	if err != nil {
		if attributed := tf.attributeRoboHedge(ctx, order, side, clientID, attempt, persistAttempts, txID); attributed != nil {
			return attributed, nil
		}
		return nil, err
	}
	if hedge == nil || strings.TrimSpace(hedge.OrderID) == "" {
		return nil, fmt.Errorf("RoboSats hedge returned no receipt")
	}
	if strings.TrimSpace(hedge.Instrument) != "" {
		order.HedgeInstrument = hedge.Instrument
	}
	if hedge.Account != nil && hedge.Account.IsPinned() {
		order.HedgeAccount = hedge.Account
	} else if order.HedgeAccount != nil && order.HedgeAccount.IsPinned() {
		hedge.Account = order.HedgeAccount
	}
	tf.attachHedgeOrderID(txID, persistAttempts, attempt, clientID, order.HedgeVenue, order.HedgeInstrument, order.HedgeAccount, hedge.OrderID)
	if cerr := tf.confirmHedgeFill(ctx, order, side, baseline, clientID, hedge); cerr != nil {
		return nil, cerr
	}
	return hedge, nil
}

// attributeRoboHedge reconciles a failed RoboSats placement: when the venue
// proves this trade's order filled and the live position is consistent, the
// fill is attributed so the trade can proceed. Anything else returns nil and
// the caller parks the original error.
func (tf *TradeFlow) attributeRoboHedge(ctx context.Context, order Order, side, clientID string, attempt int, persistAttempts bool, txID uint) *cexaccount.HedgeOpenResult {
	status, qerr := tf.queryHedgeOrder(ctx, order.HedgeVenue, order.HedgeInstrument, "", clientID, order.HedgeAccount)
	if qerr != nil || !hedgeFillEnough(status, side, order.HedgeNotionalBTC) {
		return nil
	}
	inst := status.Instrument
	if strings.TrimSpace(inst) == "" {
		inst = order.HedgeInstrument
	}
	snap, perr := tf.liveHedgePosition(ctx, order.HedgeVenue, inst, order.HedgeAccount)
	if perr != nil || snap == nil || snap.Side != side || !sameBTC(snap.SizeBTC, status.FilledBTC) {
		slog.Warn("tradeflow: RoboSats hedge order filled but live position is unreadable or inconsistent; not attributing",
			"venue", order.HedgeVenue, "instrument", inst, "client_order_id", clientID, "filled_btc", status.FilledBTC, "err", perr)
		return nil
	}
	acct := order.HedgeAccount
	if snap.Account != nil && snap.Account.IsPinned() {
		acct = snap.Account
	}
	tf.attachHedgeOrderID(txID, persistAttempts, attempt, clientID, order.HedgeVenue, inst, acct, status.OrderID)
	slog.Warn("tradeflow: RoboSats hedge call errored but this trade's order filled; attributing",
		"venue", order.HedgeVenue, "instrument", inst, "order_id", status.OrderID, "filled_btc", status.FilledBTC)
	return &cexaccount.HedgeOpenResult{
		Venue:         order.HedgeVenue,
		Instrument:    inst,
		Side:          side,
		BTCNotional:   status.FilledBTC,
		OrderID:       status.OrderID,
		ClientOrderID: clientID,
		Account:       acct,
		Status:        "open_reconciled_after_error",
	}
}

// hedgeErrorOutcome is the reconciled verdict for one failed placement: exactly
// one of hedge (attribute), park (ambiguous — stop) or retry (proven absence,
// with the refreshed baseline) is set.
type hedgeErrorOutcome struct {
	hedge    *cexaccount.HedgeOpenResult
	park     error
	retry    bool
	baseline float64
}

// reconcileHedgeError resolves a failed placement by id. The venue is asked for
// THIS attempt's order and for the live position; a retry is allowed only when
// the order provably never landed and a clean live read is available, and a
// fill is attributed only when the order AND the live position agree it is this
// trade's. Every other combination parks.
func (tf *TradeFlow) reconcileHedgeError(ctx context.Context, order Order, side string, baseline float64, clientID string, placeErr error) hedgeErrorOutcome {
	status, qerr := tf.queryHedgeOrder(ctx, order.HedgeVenue, order.HedgeInstrument, "", clientID, order.HedgeAccount)
	inst := order.HedgeInstrument
	if qerr == nil && status != nil && strings.TrimSpace(status.Instrument) != "" {
		inst = status.Instrument
	}
	snap, perr := tf.liveHedgePosition(ctx, order.HedgeVenue, inst, order.HedgeAccount)

	if qerr == nil && hedgeFillEnough(status, side, order.HedgeNotionalBTC) {
		if perr != nil {
			return hedgeErrorOutcome{park: fmt.Errorf("hedge placement failed (%v) but order %q (client_order_id=%s) filled %.8f BTC; live position unreadable (%v) — parked for review", placeErr, status.OrderID, clientID, status.FilledBTC, perr)}
		}
		if snap == nil || snap.Side != side || !sameBTC(snap.SizeBTC, status.FilledBTC) {
			return hedgeErrorOutcome{park: fmt.Errorf("hedge placement failed (%v) but order %q (client_order_id=%s) filled %.8f BTC while the live position disagrees — parked for review", placeErr, status.OrderID, clientID, status.FilledBTC)}
		}
		acct := order.HedgeAccount
		if snap.Account != nil && snap.Account.IsPinned() {
			acct = snap.Account
		}
		slog.Warn("tradeflow: hedge call errored but this trade's order filled; attributing, not retrying",
			"venue", order.HedgeVenue,
			"order_id", status.OrderID,
			"client_order_id", clientID,
			"filled_btc", status.FilledBTC,
		)
		return hedgeErrorOutcome{hedge: &cexaccount.HedgeOpenResult{
			Venue:         order.HedgeVenue,
			Instrument:    status.Instrument,
			Side:          side,
			BTCNotional:   status.FilledBTC,
			OrderID:       status.OrderID,
			ClientOrderID: clientID,
			Account:       acct,
			Status:        "open_reconciled_after_error",
		}}
	}

	// Even an explicit "not found" can be a delayed lookup after a timeout.
	// Only a terminal zero-fill receipt permits a fresh client ID.
	if qerr == nil && hedgeOrderDead(status) {
		// Proven non-placement: this trade's order can never fill. A retry is
		// still gated on a clean live read — without it the next attempt's
		// confirmation has no baseline — and the baseline is refreshed so
		// another trade's position cannot be mistaken for ours later.
		if perr != nil {
			return hedgeErrorOutcome{park: fmt.Errorf("hedge placement failed (%v); order %s but the live position is unreadable (%v) — parked for review without retry", placeErr, deadStatus(status), perr)}
		}
		fresh := liveSizeOnSide(snap, side)
		if snap == nil || snap.Side != "flat" || snap.SizeBTC != 0 || fresh != baseline {
			return hedgeErrorOutcome{park: fmt.Errorf("hedge position changed during failed placement; reconcile before retry")}
		}
		return hedgeErrorOutcome{retry: true, baseline: fresh}
	}

	// Ambiguous: failed order query, a pending or short-filled order, or an
	// unrecognized state. Retrying could double-open; park instead.
	return hedgeErrorOutcome{park: fmt.Errorf("hedge placement failed (%v) and reconciliation is inconclusive (order=%s live=%s); parked for review without retry", placeErr, describeOrderQuery(status, qerr), describeLiveQuery(snap, perr))}
}

// attachHedgeOrderID records the venue's order id against a logged attempt. The
// client id (logged pre-placement) already suffices for reconciliation, so a
// failure here is warned, not fatal.
func (tf *TradeFlow) attachHedgeOrderID(txID uint, persistAttempts bool, attempt int, clientID, venue, instrument string, account *db.HedgeAccountIdentity, orderID string) {
	if !persistAttempts || strings.TrimSpace(orderID) == "" {
		return
	}
	if err := recordHedgeAttempt(tf.store, txID, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: venue, Instrument: strings.TrimSpace(instrument), Account: account, OrderID: strings.TrimSpace(orderID)}); err != nil {
		slog.Warn("tradeflow: failed to attach venue order id to hedge attempt log",
			"transaction_id", txID, "client_order_id", clientID, "order_id", orderID, "err", err)
	}
}

// Trading uses a single active position. Never net against unrelated exposure.
func (tf *TradeFlow) flatHedgeBaseline(ctx context.Context, venue, instrument string, account *db.HedgeAccountIdentity) (float64, error) {
	snap, err := tf.liveHedgePosition(ctx, venue, instrument, account)
	if err != nil {
		return 0, err
	}
	if snap == nil || snap.Side != "flat" || snap.SizeBTC != 0 {
		return 0, fmt.Errorf("expected a flat hedge account")
	}
	return 0, nil
}

// liveSizeOnSide extracts the position size when it sits on the expected side.
func liveSizeOnSide(snap *cexaccount.HedgeSnapshot, side string) float64 {
	if snap == nil || snap.Side != side {
		return 0
	}
	return snap.SizeBTC
}

// confirmHedgeFill reconciles a placed hedge order: it polls the venue for THIS
// order's fill (never the aggregate position alone — the instrument is shared
// with other trades) and additionally requires the live position to cover the
// proven fill before the trade may advance. A market hedge should fill almost
// immediately; anything still unproven when the poll budget is exhausted parks
// for review. A nil return means confirmed.
func (tf *TradeFlow) confirmHedgeFill(ctx context.Context, order Order, side string, baseline float64, clientOrderID string, hedge *cexaccount.HedgeOpenResult) error {
	orderID := hedge.OrderID
	inst := strings.TrimSpace(hedge.Instrument)
	if inst == "" {
		inst = strings.TrimSpace(order.HedgeInstrument)
	}
	acct := hedge.Account
	if acct == nil || !acct.IsPinned() {
		acct = order.HedgeAccount
	}
	for i := 0; i < hedgeConfirmAttempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("hedge order %q confirmation interrupted; parked for review", orderID)
			case <-time.After(hedgeConfirmInterval):
			}
		}
		status, qerr := tf.queryHedgeOrder(ctx, order.HedgeVenue, inst, orderID, clientOrderID, acct)
		if qerr != nil {
			// Not-found right after an acknowledged placement is likely
			// propagation lag (or a phantom receipt); any query failure just
			// consumes poll budget and parks at the end, never advances.
			slog.Warn("tradeflow: hedge fill confirmation query failed",
				"venue", order.HedgeVenue, "instrument", inst, "order_id", orderID, "attempt", i+1, "err", qerr)
			continue
		}
		if hedgeFillEnough(status, side, order.HedgeNotionalBTC) {
			posInst := inst
			if strings.TrimSpace(status.Instrument) != "" {
				posInst = status.Instrument
			}
			snap, perr := tf.liveHedgePosition(ctx, order.HedgeVenue, posInst, acct)
			if perr != nil {
				slog.Warn("tradeflow: hedge fill confirmation position check failed",
					"venue", order.HedgeVenue, "order_id", orderID, "attempt", i+1, "err", perr)
				continue
			}
			if snap != nil && snap.Side == side && sameBTC(snap.SizeBTC, status.FilledBTC) {
				// A venue can round the requested size to its lot increment.
				// Settlement must close only this order's confirmed fill.
				hedge.BTCNotional = status.FilledBTC
				if hedge.Account == nil && snap.Account != nil && snap.Account.IsPinned() {
					hedge.Account = snap.Account
				}
				return nil
			}
			slog.Warn("tradeflow: hedge order filled but live position disagrees; waiting",
				"venue", order.HedgeVenue, "order_id", orderID,
				"filled_btc", status.FilledBTC,
				"live_size_btc", liveSizeOnSide(snap, side),
			)
			continue
		}
		if hedgeOrderDead(status) {
			return fmt.Errorf("hedge order %q failed on %s (status=%s); parked for review", orderID, order.HedgeVenue, deadStatus(status))
		}
		// Pending (open / short-filled / unrecognized): keep polling, then park.
	}
	slog.Warn("tradeflow: hedge fill unconfirmed after placement",
		"venue", order.HedgeVenue,
		"order_id", orderID,
		"client_order_id", clientOrderID,
		"expected_btc", order.HedgeNotionalBTC,
		"baseline_btc", baseline,
	)
	return fmt.Errorf("hedge order %q placed but fill unconfirmed on %s after %d checks; parked for review", orderID, order.HedgeVenue, hedgeConfirmAttempts)
}

// hedgeFillEnough reports whether the venue confirms this trade's order filled
// enough to count as hedged. A partial order can still change its fill
// quantity, so only a terminal fill can determine the size to close.
func hedgeFillEnough(status *cexaccount.HedgeOrderStatus, side string, notionalBTC float64) bool {
	if status == nil {
		return false
	}
	if s := strings.TrimSpace(status.Side); s != "" && !strings.EqualFold(s, side) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(status.Status), "filled") &&
		sameBTC(status.FilledBTC, notionalBTC)
}

// hedgeOrderDead reports whether the venue confirms the order can never fill:
// a terminal state with (practically) zero fill.
func hedgeOrderDead(status *cexaccount.HedgeOrderStatus) bool {
	if status == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "cancelled", "canceled", "rejected", "expired":
		return status.FilledBTC == 0
	default:
		return false
	}
}

// deadStatus renders the dead order's state for park messages.
func deadStatus(status *cexaccount.HedgeOrderStatus) string {
	if status == nil {
		return "unknown"
	}
	return strings.ToLower(strings.TrimSpace(status.Status))
}

// describeOrderQuery renders the order reconciliation input for park messages.
func describeOrderQuery(status *cexaccount.HedgeOrderStatus, qerr error) string {
	if qerr != nil {
		return "query failed: " + qerr.Error()
	}
	if status == nil {
		return "no record"
	}
	return fmt.Sprintf("id=%s status=%s filled=%.8f", status.OrderID, deadStatus(status), status.FilledBTC)
}

// describeLiveQuery renders the live position input for park messages.
func describeLiveQuery(snap *cexaccount.HedgeSnapshot, perr error) string {
	if perr != nil {
		return "query failed: " + perr.Error()
	}
	if snap == nil {
		return "no record"
	}
	return fmt.Sprintf("side=%s size=%.8f", snap.Side, snap.SizeBTC)
}

// hedgeClientOrderID derives the deterministic per-attempt idempotency key for a
// persisted trade. The "tf-<txid>-h<attempt>" form fits every venue (INTX allows
// at most 18 chars; Binance's charset covers lowercase, digits and hyphens);
// absurdly large ids fall back to a deterministic compact hash of the same
// inputs so resumed runs still reuse the same key.
func hedgeClientOrderID(txID uint, attempt int) string {
	id := fmt.Sprintf("tf-%d-h%d", txID, attempt)
	if len(id) <= 18 {
		return id
	}
	h := fnv.New64a()
	fmt.Fprintf(h, "%d/%d", txID, attempt)
	return fmt.Sprintf("hx%012x", h.Sum64()&0xffffffffffff)
}

// ephemeralHedgeBase mints a unique-per-invocation key base for trades without a
// persisted row (no tx id to derive from). Callers append the attempt number,
// so retries stay distinct and concurrent unpersisted trades never share a
// venue idempotency key.
func ephemeralHedgeBase() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("h0-%x", uint32(time.Now().UnixNano()))
	}
	return "h0-" + hex.EncodeToString(b[:])
}

// runAsk will execute the ask-side cycle (sell BTC on CEX, long hedge, deposit to CEX).
// Planned pre-trade checks: API key permissions, sufficient CEX capital for the long
// hedge (and security deposit when the offer requires one). Whitelist/LND withdrawal
// checks are not needed on the ask path.
func (tf *TradeFlow) runAsk(_ context.Context, _ Order) (*Result, error) {
	return nil, fmt.Errorf("tradeflow: ask-side trade cycle is not implemented yet")
}

func validate(o Order) error {
	if strings.EqualFold(strings.TrimSpace(o.Dex), "mostro") && (strings.ToLower(strings.TrimSpace(o.MarketSide)) != "bid" || o.ResolvedRoute == nil || !o.ResolvedRoute.UsesLightning()) {
		return ErrMostroRoute()
	}

	if o.ResolvedRoute != nil && !o.ResolvedRoute.ValidForExecution() {
		return RouteProblem("tradeflow: invalid resolved_route")
	}
	side := strings.ToLower(strings.TrimSpace(o.MarketSide))
	if side != "bid" && side != "ask" {
		return RouteProblem("tradeflow: market_side must be \"bid\" or \"ask\", got %q", o.MarketSide)
	}
	if strings.TrimSpace(o.Provider) == "" {
		return RouteProblem("tradeflow: provider is required")
	}
	if o.BTCAmount <= 0 {
		return RouteProblem("tradeflow: btc_amount must be greater than zero")
	}
	if o.RequiredCapital <= 0 {
		return RouteProblem("tradeflow: required_capital must be greater than zero")
	}
	if o.RoutingFeeAllowanceSat < 0 || o.CEXWithdrawalFeeBTC < 0 || o.SwapSafetyHeadroomBTC < 0 {
		return RouteProblem("tradeflow: swap fee allowances and safety headroom cannot be negative")
	}
	mode := cexaccount.NormalizeTradeMode(o.TradeMode)
	if o.ResolvedRoute != nil && o.ResolvedRoute.UsesLightning() && o.RequiredBTCLiquidity <= 0 {
		return RouteProblem("tradeflow: required_btc_liquidity must be greater than zero for Swap_main2lightning routes")
	}
	if mode == cexaccount.TradeModeHedgelessDoubleCollateral {
		// Hedgeless execution intentionally has a narrow support matrix. Rejecting
		// unsupported sides/venues/providers here prevents a partially completed
		// money flow from discovering the limitation after BTC has moved.
		if side != "bid" {
			return ErrHedgelessAskSide()
		}
		if o.RequiredBTCLiquidity <= 0 {
			return RouteProblem("tradeflow: required_btc_liquidity must be greater than zero in hedgeless mode")
		}
		if o.SecurityDepositBTC < 0 || o.RequiredBTCLiquidity+1e-12 < o.BTCAmount+o.SecurityDepositBTC {
			return RouteProblem("tradeflow: required_btc_liquidity must cover btc_amount plus security_deposit_btc")
		}
		if strings.TrimSpace(o.OfferID) == "" || strings.TrimSpace(o.Dex) == "" {
			return RouteProblem("tradeflow: offer_id and dex are required in hedgeless mode")
		}
		if o.FiatAmount <= 0 {
			return RouteProblem("tradeflow: fiat_amount must be greater than zero in hedgeless mode")
		}
		switch strings.ToLower(strings.TrimSpace(o.Dex)) {
		case "bisq", "hodlhodl", "robosats", "peachbitcoin":
		default:
			return ErrHedgelessDEX(o.Dex)
		}
		switch strings.ToLower(strings.TrimSpace(o.Provider)) {
		case "binance", "kraken", "coinbase":
		default:
			return ErrHedgelessProvider(o.Provider, "Binance", "Kraken", "Coinbase")
		}
	} else {
		if strings.TrimSpace(o.HedgeVenue) == "" {
			return ErrNoHedgeVenue()
		}
		if strings.TrimSpace(o.HedgeSide) == "" {
			return RouteProblem("tradeflow: hedge_side is required")
		}
		if o.HedgeNotionalBTC <= 0 {
			return RouteProblem("tradeflow: hedge_notional_btc must be greater than zero")
		}
	}
	return nil
}

func robosatsOfferInput(order Order, txID uint) dexaccount.OfferInput {
	var selected struct {
		Terms *robosats.NativeTerms `json:"native_terms"`
	}
	_ = json.Unmarshal(order.SelectedOffer, &selected)
	method := strings.TrimSpace(order.PaymentMethod)
	if method == "" && len(order.PaymentMethods) == 1 {
		method = order.PaymentMethods[0]
	}
	maxBond := int64FromOfferJSON(order.SelectedOffer, "max_bond_sat")
	if maxBond < 0 {
		maxBond = 0
	}
	if maxBond == 0 {
		maxBond = dexaccount.BTCToSats(order.SecurityDepositBTC)
	}
	maxEscrow := int64FromOfferJSON(order.SelectedOffer, "max_escrow_sat")
	if maxEscrow <= 0 {
		maxEscrow = dexaccount.BTCToSats(order.RequiredBTCLiquidity - order.SecurityDepositBTC)
		if maxEscrow <= 0 {
			maxEscrow = dexaccount.BTCToSats(order.BTCAmount)
		}
	}
	return dexaccount.OfferInput{
		Exchange:        strings.TrimSpace(order.Dex),
		OfferID:         strings.TrimSpace(order.OfferID),
		BTCAmount:       order.BTCAmount,
		FiatAmount:      order.FiatAmount,
		RequestID:       uint64(txID),
		VenueNodePubKey: strings.TrimSpace(stringFromOfferJSON(order.SelectedOffer, "venue_node_pubkey")),
		ProtocolVersion: int(int64FromOfferJSON(order.SelectedOffer, "protocol_version")),
		SourceEventID:   strings.TrimSpace(stringFromOfferJSON(order.SelectedOffer, "source_event_id")),
		FiatCurrency:    order.FiatCurrency,
		PaymentMethod:   method,
		MaxPaymentSat:   maxEscrow,
		MaxBondSat:      maxBond,
		RoutingFeeSat:   routingFeeLimit(order),
		CoordinatorID:   strings.TrimSpace(stringFromOfferJSON(order.SelectedOffer, "venue_coordinator_id")),
		QuoteID:         firstNonEmpty(order.QuoteID, stringFromOfferJSON(order.SelectedOffer, "quote_id")),
		NativeTerms:     selected.Terms,
		BondFeeSat:      int64FromOfferJSON(order.SelectedOffer, "bond_fee_sat"),
		EscrowFeeSat:    int64FromOfferJSON(order.SelectedOffer, "escrow_fee_sat"),
	}
}

func int64FromOfferJSON(raw []byte, field string) int64 {
	var offer map[string]any
	if json.Unmarshal(raw, &offer) != nil {
		return 0
	}
	switch value := offer[field].(type) {
	case float64:
		return int64(value)
	case json.Number:
		n, _ := value.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return n
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
