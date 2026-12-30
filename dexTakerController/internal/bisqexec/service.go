package bisqexec

import (
	"commons/apierror"
	"commons/bisqroute"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/dexconnections"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/pretrade"
	"dexTakerController/internal/tradeflow"
)

const (
	quoteTTL                   = 60 * time.Second
	acceptedDeadline           = db.DefaultBisqAcceptedDeadline
	hedgelessOnChainFeeFloor   = int64(400)  // minimum reserved LND miner fee
	hedgelessDefaultOnChainFee = int64(2500) // conservative fallback when fee estimator is unavailable
	hedgelessEstimatedTxVBytes = int64(250)  // 2-in/2-out P2WPKH upper bound for LND send
	hedgelessFeeConfTarget     = 2
	hedgelessMaxFeeSatPerVB    = int64(500)
)

// FeeRateEstimator estimates LND on-chain sat/vB rates for hedgeless funding fee caps.
type FeeRateEstimator interface {
	EstimateFeeRate(ctx context.Context, confTarget int) (int64, error)
}

// Daemon is the Bisq v1 connector subset used for quoting and preflight.
type Daemon interface {
	RequireGuardVersion(context.Context) error
	RequireNetworkReady(context.Context) error
	QuoteTakeOffer(context.Context, string, bisq.QuoteTakeOfferParams) (*bisq.TakeOfferQuote, error)
	GetPaymentAccounts(context.Context) ([]bisq.PaymentAccount, error)
	RequireFundingAddress(context.Context, string) error
}

type Store interface {
	GetBisqPaymentAccountMapping(ctx context.Context, method, currency string) (*db.BisqPaymentAccountMapping, error)
	ActiveBisqFundingDestination(ctx context.Context) (*db.BisqFundingDestination, error)
	CreateBisqExecutionQuote(ctx context.Context, quote *db.BisqExecutionQuote) error
	GetBisqExecutionQuote(ctx context.Context, id string) (*db.BisqExecutionQuote, error)
	GetBisqExecutionQuoteByIdempotency(ctx context.Context, key string) (*db.BisqExecutionQuote, error)
	GetTransaction(id uint) (*db.Transaction, error)
}

type WhitelistFetcher interface {
	WhitelistedBTCAddresses(ctx context.Context, provider string) ([]string, error)
}

type Runner interface {
	Run(ctx context.Context, order tradeflow.Order) (*tradeflow.Result, error)
	CheckFeasibility(context.Context, tradeflow.Order, *pretrade.Report) error
}

// QuoteRequest is the operator-facing quote input.
type QuoteRequest struct {
	OfferID            string
	BTCAmountSats      uint64
	TradeMode          string
	PaymentMethod      string
	PaymentMethods     []string
	FiatCurrency       string
	Provider           string
	ResolvedRoute      *db.ResolvedRoute
	SelectedOffer      json.RawMessage
	MaxCexFiatSpend    float64
	MaxWalletDebitSats uint64
	MinFiatProceeds    float64
}

// QuoteResult is returned to the UI for confirmation.
type QuoteResult struct {
	QuoteID             string                `json:"quote_id"`
	ExpiresAt           time.Time             `json:"expires_at"`
	TradeMode           string                `json:"trade_mode"`
	PaymentAccountID    string                `json:"payment_account_id"`
	FundingAddress      string                `json:"funding_address"`
	TradeAmountSats     uint64                `json:"trade_amount_sats"`
	SecurityDepositSats uint64                `json:"security_deposit_sats"`
	TakerFeeSats        uint64                `json:"taker_fee_sats"`
	MiningFeeSats       uint64                `json:"mining_fee_sats"`
	TotalToPaySats      uint64                `json:"total_to_pay_sats"`
	HedgelessFeeSats    int64                 `json:"hedgeless_network_fee_sats,omitempty"`
	FiatAmount          float64               `json:"fiat_amount"`
	Volume              string                `json:"volume"`
	Limits              db.BisqSpendingLimits `json:"limits"`
	IsBtcWalletFunded   bool                  `json:"is_btc_wallet_funded"`
	MissingSats         uint64                `json:"missing_sats"`
}

// AcceptRequest binds a stored quote to an idempotent execution.
type AcceptRequest struct {
	QuoteID        string
	IdempotencyKey string
}

// AcceptResult is the HTTP 202 payload.
type AcceptResult struct {
	TransactionID uint   `json:"transaction_id"`
	Accepted      bool   `json:"accepted"`
	Stage         string `json:"stage"`
	TradeMode     string `json:"trade_mode"`
}

type anomalyNotifier interface {
	Enabled() bool
	NotifyAnomaly(ctx context.Context, exchange, tradeID, reason, detail string) error
}

// Service quotes, accepts, and runs durable Bisq v1 bid execution.
type Service struct {
	OnTaken        func(context.Context, uint) // called under execution lock after durable take
	daemon         Daemon
	store          Store
	whitelist      WhitelistFetcher
	runner         Runner
	feeMu          sync.RWMutex
	feeEstimator   FeeRateEstimator
	anomaly        anomalyNotifier
	now            func() time.Time
	enqueue        func(uint)
	enabled        bool
	workersEnabled bool
	routeQuoter    RouteQuoter
}

var (
	ErrAutomatedDisabled = errors.New("automated Bisq execution is not ready")
	ErrQuoteExpired      = errors.New("bisq quote has expired")
	ErrIdempotencyReuse  = errors.New("idempotency key was reused with different parameters")
)

func New(daemon Daemon, store Store, whitelist WhitelistFetcher, runner Runner) *Service {
	svc := &Service{daemon: daemon, store: store, whitelist: whitelist, runner: runner, now: time.Now}
	return svc
}

// Enabled is a deployment gate for new Bisq trade acceptance, not a bypass for
// connector readiness checks. Setting enabled also sets workersEnabled by
// default; call WithWorkerEnabled separately to run drain-only recovery while
// pausing new trade intake.
func (s *Service) WithEnabled(enabled bool) *Service {
	s.enabled = enabled
	s.workersEnabled = enabled
	return s
}

// WithWorkerEnabled controls whether already-accepted Bisq execution runs
// continue advancing and settling even when new trade acceptance is paused.
func (s *Service) WithWorkerEnabled(enabled bool) *Service {
	s.workersEnabled = enabled
	return s
}

func (s *Service) WithNow(now func() time.Time) *Service {
	s.now = now
	return s
}

func (s *Service) WithEnqueue(fn func(uint)) *Service {
	s.enqueue = fn
	return s
}

// WithAnomalyNotifier attaches operator alerting for manual-review parks.
func (s *Service) WithAnomalyNotifier(n anomalyNotifier) *Service {
	s.anomaly = n
	return s
}

// WithFeeEstimator attaches a live on-chain fee estimator used to size
// hedgeless LND->Bisq funding fee caps dynamically instead of using a static cap.
func (s *Service) WithFeeEstimator(est FeeRateEstimator) *Service {
	s.SetFeeEstimator(est)
	return s
}

// SetFeeEstimator updates the live on-chain fee estimator safely after startup
// (e.g. once async LND initialization finishes).
func (s *Service) SetFeeEstimator(est FeeRateEstimator) {
	s.feeMu.Lock()
	s.feeEstimator = est
	s.feeMu.Unlock()
}

// QuoteVenues returns the authoritative spot provider, trade mode, and hedge
// venue recorded on a stored Bisq execution quote so HTTP boundaries can
// enforce VenuePolicy before accepting execution.
func (s *Service) QuoteVenues(ctx context.Context, quoteID string) (provider, tradeMode, hedgeVenue string, alreadyAccepted bool, err error) {
	if s.store == nil {
		return "", "", "", false, ErrAutomatedDisabled
	}
	q, err := s.store.GetBisqExecutionQuote(ctx, strings.TrimSpace(quoteID))
	if err != nil {
		return "", "", "", false, err
	}
	if q == nil {
		return "", "", "", false, db.ErrBisqQuoteNotFound
	}
	var route db.ResolvedRoute
	if err := json.Unmarshal(q.ResolvedRoute, &route); err != nil {
		return "", "", "", q.TransactionID != nil, fmt.Errorf("parse stored resolved_route: %w", err)
	}
	if q.TransactionID == nil && (q.TradeMode != route.TradeMode || (q.TradeMode != pretrade.TradeModeHedgefullSingleCollateral && q.TradeMode != pretrade.TradeModeHedgelessDoubleCollateral)) {
		return "", "", "", false, quoteMismatch(errors.New("invalid or inconsistent stored Bisq trade mode"))
	}
	hedge := route.HedgeVenue
	if strings.EqualFold(strings.TrimSpace(q.TradeMode), "hedgeless_double_collateral") {
		hedge = ""
	}
	return route.Provider, q.TradeMode, hedge, q.TransactionID != nil, nil
}

func (s *Service) hedgelessFundingFeeCapSats(ctx context.Context) (int64, error) {
	s.feeMu.RLock()
	est := s.feeEstimator
	s.feeMu.RUnlock()
	if est == nil {
		return hedgelessDefaultOnChainFee, nil
	}
	rate, err := est.EstimateFeeRate(ctx, hedgelessFeeConfTarget)
	if err != nil {
		return 0, fmt.Errorf("estimate LND on-chain fee rate for Bisq funding: %w", err)
	}
	if rate < 1 {
		rate = 1
	}
	if rate > hedgelessMaxFeeSatPerVB {
		return 0, fmt.Errorf("estimated on-chain fee rate %d sat/vB exceeds safety cap %d sat/vB", rate, hedgelessMaxFeeSatPerVB)
	}
	// 1.5x safety headroom over an estimated 2-in/2-out P2WPKH tx (250 vB).
	capSats := int64(math.Ceil(float64(rate*hedgelessEstimatedTxVBytes) * 1.5))
	if capSats < hedgelessOnChainFeeFloor {
		capSats = hedgelessOnChainFeeFloor
	}
	return capSats, nil
}

func (s *Service) Quote(ctx context.Context, req QuoteRequest) (*QuoteResult, error) {
	if s.daemon == nil || s.store == nil {
		return nil, setupProblem("daemon or store missing",
			"Automated Bisq trading isn't set up on this Taker Controller (no Bisq daemon or database). Check its Bisq configuration and restart it.")
	}
	if err := s.daemon.RequireGuardVersion(ctx); err != nil {
		return nil, setupProblem(err.Error(),
			"The Bisq daemon isn't running the guarded build this bot requires, so Bisq offers can't be taken: %s. Update or restart the Bisq daemon.", err.Error())
	}
	if err := s.daemon.RequireNetworkReady(ctx); err != nil {
		return nil, setupProblem(err.Error(),
			"The Bisq daemon is not synced to the P2P, Bitcoin, or DAO network yet: %s. Wait for Bisq to sync before trading.", err.Error())
	}
	if req.ResolvedRoute == nil {
		return nil, tradeflow.RouteProblem("resolved_route is required")
	}
	if err := req.ResolvedRoute.ValidateAuthoritativeSnapshot(); err != nil {
		return nil, tradeflow.RouteProblem("invalid resolved_route: %w", err)
	}
	if req.ResolvedRoute.TargetDirection != "bid" || req.ResolvedRoute.MarketSide != "bid" ||
		!strings.EqualFold(req.ResolvedRoute.Provider, req.Provider) || req.ResolvedRoute.TradeMode != req.TradeMode {
		return nil, tradeflow.RouteProblem("Bisq quote requires a matching bid-side route and provider")
	}
	if math.IsNaN(req.MaxCexFiatSpend) || math.IsInf(req.MaxCexFiatSpend, 0) || req.MaxCexFiatSpend < 0 ||
		math.IsNaN(req.MinFiatProceeds) || math.IsInf(req.MinFiatProceeds, 0) || req.MinFiatProceeds < 0 {
		return nil, tradeflow.RouteProblem("Bisq limits must be finite and non-negative")
	}
	if req.BTCAmountSats == 0 {
		req.BTCAmountSats = uint64(dexaccount.BTCToSats(req.ResolvedRoute.BTCAmount))
	}
	if req.BTCAmountSats == 0 {
		return nil, apierror.New("invalid_amount", "Enter a BTC amount greater than zero for this Bisq trade.").WithStatus(http.StatusBadRequest)
	}
	method := strings.TrimSpace(req.PaymentMethod)
	currency := strings.ToUpper(strings.TrimSpace(req.FiatCurrency))
	if currency == "" {
		currency = strings.ToUpper(strings.TrimSpace(req.ResolvedRoute.FiatCurrency))
	}
	mapping, err := s.store.GetBisqPaymentAccountMapping(ctx, method, currency)
	if err != nil {
		return nil, err
	}
	if mapping == nil || strings.TrimSpace(mapping.BisqPaymentAccountID) == "" {
		return nil, setupProblem(fmt.Sprintf("no Bisq payment-account mapping for %s/%s", method, currency),
			"No Bisq payment account is linked to %s in %s. Link one under Trading Accounts → Bisq, then request the quote again.", displayMethod(method), currency)
	}
	accounts, err := s.daemon.GetPaymentAccounts(ctx)
	if err != nil {
		return nil, err
	}
	account, err := matchPaymentAccount(accounts, mapping.BisqPaymentAccountID, method, currency)
	if err != nil {
		return nil, err
	}
	dest, err := s.store.ActiveBisqFundingDestination(ctx)
	if err != nil {
		return nil, err
	}
	if dest == nil || strings.TrimSpace(dest.Address) == "" {
		return nil, setupProblem("no designated Bisq funding address",
			"No Bisq funding address is designated, so the bot can't fund Bisq trades. Designate one under Trading Accounts → Bisq.")
	}
	if err := s.daemon.RequireFundingAddress(ctx, dest.Address); err != nil {
		return nil, err
	}
	if !strings.EqualFold(req.TradeMode, "hedgeless_double_collateral") {
		if s.whitelist == nil {
			return nil, setupProblem("CEX whitelist is not configured",
				"The exchange withdrawal whitelist isn't configured on this Taker Controller, so hedgefull Bisq trades can't send BTC to the Bisq wallet. Check its exchange configuration, or use hedgeless mode.")
		}
		listed, err := s.whitelist.WhitelistedBTCAddresses(ctx, req.Provider)
		if err != nil {
			return nil, err
		}
		if !pretrade.AddressIsWhitelisted(dest.Address, listed) {
			return nil, setupProblem(fmt.Sprintf("designated Bisq address is not approved at %s", req.Provider),
				"The Bisq funding address %s isn't on %s's withdrawal whitelist, so BTC can't be sent there. Add it to the whitelist on %s, then try again.", dest.Address, req.Provider, req.Provider)
		}
	}
	daemonQuote, err := s.daemon.QuoteTakeOffer(ctx, strings.TrimSpace(req.OfferID), bisq.QuoteTakeOfferParams{
		PaymentAccountID: account.ID,
		AmountSats:       req.BTCAmountSats,
	})
	if bisq.RPCUnimplemented(err) {
		return nil, setupProblem("daemon is missing QuoteTakeOffer",
			"The Bisq daemon doesn't support quoting take-offers, so this bot can't price Bisq trades. Update the Bisq daemon to the guarded build.")
	}
	if err != nil {
		return nil, err
	}
	if daemonQuote == nil || daemonQuote.OfferID != strings.TrimSpace(req.OfferID) || daemonQuote.PaymentAccountID != account.ID ||
		!daemonQuote.IsBuyOffer || !daemonQuote.IsCurrencyForTakerFeeBtc || !strings.EqualFold(daemonQuote.CurrencyCode, currency) ||
		daemonQuote.VolumeAsLong <= 0 || daemonQuote.TotalToPaySats < daemonQuote.TradeAmountSats {
		return nil, quoteMismatch(errors.New("daemon quote does not match the requested BTC-fee bid trade"))
	}
	if daemonQuote.TradeAmountSats != req.BTCAmountSats {
		return nil, apierror.Wrapf(fmt.Errorf("daemon trade amount %d does not match requested %d", daemonQuote.TradeAmountSats, req.BTCAmountSats), CodeBisqQuoteMismatch,
			"Bisq would trade %d sats instead of the %d sats you asked for (the offer's limits may have changed). Refresh the offer and request a new Bisq quote.", daemonQuote.TradeAmountSats, req.BTCAmountSats).WithStatus(http.StatusConflict)
	}
	fiat := bisq.FiatAmountFromVolumeAsLong(daemonQuote.VolumeAsLong)
	if s.routeQuoter == nil {
		return nil, setupProblem("authoritative route quoter is not configured",
			"This Taker Controller can't reach the Unified API to re-price Bisq trades (its route quoter isn't configured). Check its Unified API settings and restart it.")
	}
	fundingFeeCap := uint64(0)
	if req.TradeMode == "hedgeless_double_collateral" {
		capSats, feeErr := s.hedgelessFundingFeeCapSats(ctx)
		if feeErr != nil {
			return nil, setupProblem(feeErr.Error(),
				"Could not estimate a safe Bitcoin fee cap for hedgeless Bisq funding: %s.", feeErr.Error())
		}
		fundingFeeCap = uint64(capSats)
	}
	route, err := s.routeQuoter.RequoteBisq(ctx, bisqroute.Request{
		OfferID: req.OfferID, Provider: req.Provider, TradeMode: req.TradeMode, FiatCurrency: currency,
		TradeAmountSats: daemonQuote.TradeAmountSats, TotalToPaySats: daemonQuote.TotalToPaySats,
		SecurityDepositSats: daemonQuote.SecurityDepositSats, TakerFeeSats: daemonQuote.TakerFeeSats,
		MiningFeeSats: daemonQuote.MiningFeeSats, VolumeAsLong: daemonQuote.VolumeAsLong, FundingFeeCapSats: fundingFeeCap,
	})
	if err != nil {
		return nil, err
	}
	if route == nil {
		return nil, quoteMismatch(errors.New("missing authoritative route"))
	}
	exactFiat := float64(daemonQuote.VolumeAsLong) / 1e4
	fiatMatches := math.Abs(route.FiatAmount-exactFiat) <= 0.00001 || math.Abs(route.FiatAmount-fiat) <= 0.00001
	if route.ValidateAuthoritativeSnapshot() != nil || !strings.EqualFold(route.Provider, req.Provider) || route.TradeMode != req.TradeMode || route.MarketSide != "bid" || !bisqroute.MatchesSettlement(req.TradeMode, route.Settlement) ||
		!strings.EqualFold(route.FiatCurrency, currency) || dexaccount.BTCToSats(route.BTCAmount) != int64(daemonQuote.TradeAmountSats) || !fiatMatches || route.RequiredCapital <= 0 || math.IsNaN(route.RequiredCapital) || math.IsInf(route.RequiredCapital, 0) {
		return nil, quoteMismatch(errors.New("authoritative route does not match daemon quote"))
	}
	limits := db.BisqSpendingLimits{
		MaxFundingFeeSats:  fundingFeeCap,
		MaxCexFiatSpend:    req.MaxCexFiatSpend,
		MaxWalletDebitSats: req.MaxWalletDebitSats,
		MinFiatProceeds:    req.MinFiatProceeds,
	}
	if limits.MaxWalletDebitSats == 0 {
		limits.MaxWalletDebitSats = daemonQuote.TotalToPaySats
	}
	if limits.MinFiatProceeds == 0 {
		limits.MinFiatProceeds = fiat
	}
	if limits.MaxCexFiatSpend == 0 {
		limits.MaxCexFiatSpend = tradeflow.DefaultBisqCexSpend(route)
	}
	if daemonQuote.TotalToPaySats > limits.MaxWalletDebitSats {
		return nil, limitExceeded(fmt.Errorf("total to pay %d exceeds max wallet debit %d", daemonQuote.TotalToPaySats, limits.MaxWalletDebitSats),
			"This Bisq trade would take %d sats from the wallet, more than the %d sats limit. Lower the amount or raise the limit.", daemonQuote.TotalToPaySats, limits.MaxWalletDebitSats)
	}
	if fiat+1e-9 < limits.MinFiatProceeds || (req.MinFiatProceeds > 0 && int64(math.Round(req.MinFiatProceeds*1e4)) > daemonQuote.VolumeAsLong) {
		return nil, limitExceeded(fmt.Errorf("quoted fiat volume %.4f (rounded %.2f) is below minimum proceeds %.2f", float64(daemonQuote.VolumeAsLong)/1e4, fiat, limits.MinFiatProceeds),
			"This Bisq trade would pay %.2f %s, below the %.2f %s minimum you set. Raise the amount or lower the minimum.", fiat, currency, limits.MinFiatProceeds, currency)
	}
	if route.RequiredCapital-1e-9 > limits.MaxCexFiatSpend {
		return nil, limitExceeded(fmt.Errorf("required CEX spend %.2f exceeds max fiat spend %.2f", route.RequiredCapital, limits.MaxCexFiatSpend),
			"This Bisq trade needs %.2f %s on %s, more than the %.2f %s spending limit. Lower the amount or raise the limit.", route.RequiredCapital, currency, req.Provider, limits.MaxCexFiatSpend, currency)
	}
	quoteJSON, _ := json.Marshal(daemonQuote)
	limitsJSON, _ := json.Marshal(limits)
	routeJSON, _ := json.Marshal(route)
	row := &db.BisqExecutionQuote{
		ID:               uuid.NewString(),
		OfferID:          strings.TrimSpace(req.OfferID),
		TradeMode:        strings.TrimSpace(req.TradeMode),
		PaymentAccountID: account.ID,
		LocalAccountID:   &mapping.LocalAccountID,
		Quote:            quoteJSON,
		Limits:           limitsJSON,
		ResolvedRoute:    routeJSON,
		SelectedOffer:    req.SelectedOffer,
		PaymentMethod:    method,
		FundingAddress:   dest.Address,
		ExpiresAt:        s.now().UTC().Add(quoteTTL),
		CreatedAt:        s.now().UTC(),
	}
	_, order, err := planFromQuote(row)
	if err != nil {
		return nil, err
	}
	if s.runner == nil {
		return nil, ErrAutomatedDisabled
	}
	if err := s.runner.CheckFeasibility(ctx, order, nil); err != nil {
		return nil, limitExceeded(err, "Bisq trade cannot be executed within the current limits. %s", err.Error())
	}
	if err := s.store.CreateBisqExecutionQuote(ctx, row); err != nil {
		return nil, err
	}
	result := &QuoteResult{
		QuoteID:             row.ID,
		ExpiresAt:           row.ExpiresAt,
		TradeMode:           row.TradeMode,
		PaymentAccountID:    account.ID,
		FundingAddress:      dest.Address,
		TradeAmountSats:     daemonQuote.TradeAmountSats,
		SecurityDepositSats: daemonQuote.SecurityDepositSats,
		TakerFeeSats:        daemonQuote.TakerFeeSats,
		MiningFeeSats:       daemonQuote.MiningFeeSats,
		TotalToPaySats:      daemonQuote.TotalToPaySats,
		FiatAmount:          fiat,
		Volume:              daemonQuote.Volume,
		Limits:              limits,
		IsBtcWalletFunded:   daemonQuote.IsBtcWalletFunded,
		MissingSats:         daemonQuote.MissingSats,
	}
	if strings.EqualFold(row.TradeMode, "hedgeless_double_collateral") {
		result.HedgelessFeeSats = int64(fundingFeeCap)
	}
	return result, nil
}

func (s *Service) Accept(ctx context.Context, req AcceptRequest) (*AcceptResult, error) {
	store, durable := s.store.(DurableStore)
	driver, resumable := s.runner.(StepRunner)
	if !durable {
		return nil, ErrAutomatedDisabled
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return nil, fmt.Errorf("idempotency_key is required")
	}
	existing, err := s.store.GetBisqExecutionQuoteByIdempotency(ctx, key)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if strings.TrimSpace(existing.ID) != strings.TrimSpace(req.QuoteID) {
			return nil, ErrIdempotencyReuse
		}
		if existing.TransactionID != nil {
			// A retry is a read, including after the deployment gate is disabled.
			// Never present a legacy row without a durable run as resumable.
			run, _, err := store.GetBisqRun(ctx, *existing.TransactionID)
			if err != nil {
				return nil, fmt.Errorf("load accepted execution: %w", err)
			}
			if run.Version != db.BisqExecutionVersion || run.QuoteID != existing.ID || run.RequestKey != key {
				return nil, db.ErrBisqConflict
			}
			return &AcceptResult{TransactionID: run.TransactionID, Accepted: true, Stage: run.Stage, TradeMode: existing.TradeMode}, nil
		}
	}
	if !s.enabled || !resumable {
		return nil, ErrAutomatedDisabled
	}
	quote, err := s.store.GetBisqExecutionQuote(ctx, req.QuoteID)
	if err != nil {
		return nil, err
	}
	if !s.now().Before(quote.ExpiresAt) && quote.AcceptedAt == nil {
		return nil, ErrQuoteExpired
	}
	if quote.IdempotencyKey != nil && strings.TrimSpace(*quote.IdempotencyKey) != "" && strings.TrimSpace(*quote.IdempotencyKey) != key {
		return nil, ErrIdempotencyReuse
	}
	_, order, err := planFromQuote(quote)
	if err != nil {
		return nil, err
	}
	if binder, ok := driver.(interface {
		BindBisqOrder(context.Context, *tradeflow.Order) error
	}); ok {
		if err := binder.BindBisqOrder(ctx, &order); err != nil {
			return nil, err
		}
	}
	if err := driver.BisqReady(ctx, order); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAutomatedDisabled, err)
	}
	unlock, err := tradeflow.BeginTrade(ctx, store, order)
	if err != nil {
		return nil, err
	}
	defer unlock()
	tx, err := store.AcceptBisqQuote(ctx, quote.ID, key, func(q *db.BisqExecutionQuote, now time.Time) (*db.Transaction, error) {
		return acceptedRow(q, key, now, order)
	})
	if err != nil {
		return nil, err
	}
	if s.enqueue != nil {
		s.enqueue(tx.ID)
	}
	return &AcceptResult{TransactionID: tx.ID, Accepted: true, Stage: db.BisqStageAccepted, TradeMode: quote.TradeMode}, nil
}

func (s *Service) Execute(ctx context.Context, transactionID uint) {
	s.executeDurable(ctx, transactionID)
}

func (s *Service) RunPeriodic(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.resume(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) resume(ctx context.Context) {
	store, ok := s.store.(DurableStore)
	if !s.workersEnabled || !ok {
		return
	}
	rows, err := store.ListBisqRuns(ctx)
	if err != nil {
		return
	}
	for i := range rows {
		s.Execute(ctx, rows[i].TransactionID)
	}
}

func planFromQuote(quote *db.BisqExecutionQuote) (*db.BisqExecutionPlan, tradeflow.Order, error) {
	var daemonQuote bisq.TakeOfferQuote
	if err := json.Unmarshal(quote.Quote, &daemonQuote); err != nil {
		return nil, tradeflow.Order{}, fmt.Errorf("parse stored daemon quote: %w", err)
	}
	var limits db.BisqSpendingLimits
	if err := json.Unmarshal(quote.Limits, &limits); err != nil {
		return nil, tradeflow.Order{}, fmt.Errorf("parse stored limits: %w", err)
	}
	var route db.ResolvedRoute
	if err := json.Unmarshal(quote.ResolvedRoute, &route); err != nil {
		return nil, tradeflow.Order{}, fmt.Errorf("parse stored resolved_route: %w", err)
	}
	fiat := bisq.FiatAmountFromVolumeAsLong(daemonQuote.VolumeAsLong)
	plan := &db.BisqExecutionPlan{
		Version:             db.BisqExecutionVersion,
		QuoteID:             quote.ID,
		PaymentAccountID:    quote.PaymentAccountID,
		FundingAddress:      quote.FundingAddress,
		TradeAmountSats:     daemonQuote.TradeAmountSats,
		SecurityDepositSats: daemonQuote.SecurityDepositSats,
		TakerFeeSats:        daemonQuote.TakerFeeSats,
		MiningFeeSats:       daemonQuote.MiningFeeSats,
		TotalToPaySats:      daemonQuote.TotalToPaySats,
		Volume:              daemonQuote.Volume,
		VolumeAsLong:        daemonQuote.VolumeAsLong,
		FiatAmount:          fiat,
		MaxWalletDebitSats:  limits.MaxWalletDebitSats,
		MaxCexFiatSpend:     limits.MaxCexFiatSpend,
		MaxFundingFeeSats:   limits.MaxFundingFeeSats,
		MinFiatProceeds:     limits.MinFiatProceeds,
		MinVolumeAsLong:     minVolumeAsLong(limits.MinFiatProceeds, daemonQuote.VolumeAsLong),
	}
	if quote.LocalAccountID != nil {
		plan.LocalAccountID = *quote.LocalAccountID
	}
	order := tradeflow.Order{
		Provider:               route.Provider,
		MarketSide:             route.MarketSide,
		BTCAmount:              dexaccount.SatsToBTC(int64(daemonQuote.TradeAmountSats)),
		FiatCurrency:           route.FiatCurrency,
		RequiredCapital:        route.RequiredCapital,
		RequiredBTCLiquidity:   dexaccount.SatsToBTC(int64(daemonQuote.TotalToPaySats)),
		SecurityDepositBTC:     dexaccount.SatsToBTC(int64(daemonQuote.SecurityDepositSats)),
		HedgeVenue:             route.HedgeVenue,
		HedgeSide:              route.HedgeSide,
		HedgeNotionalBTC:       route.HedgeNotional,
		Leverage:               route.Leverage,
		OfferID:                quote.OfferID,
		Dex:                    "bisq",
		FiatAmount:             fiat,
		SelectedOffer:          quote.SelectedOffer,
		PaymentMethod:          quote.PaymentMethod,
		TradeMode:              quote.TradeMode,
		ResolvedRoute:          &route,
		RoutingFeeAllowanceSat: route.RoutingFeeAllowanceSat,
		CEXWithdrawalFeeBTC:    route.CEXWithdrawalFeeBTC,
		SwapSafetyHeadroomBTC:  route.SwapSafetyHeadroomBTC,
		BisqPlan:               plan,
	}
	return plan, order, nil
}

func matchPaymentAccount(accounts []bisq.PaymentAccount, id, method, currency string) (bisq.PaymentAccount, error) {
	id = strings.TrimSpace(id)
	for _, account := range accounts {
		if account.ID != id {
			continue
		}
		if method != "" && account.PaymentMethodID != "" && !dexconnections.MethodMatches(method, account.PaymentMethodID) && !strings.Contains(strings.ToLower(method), strings.ToLower(account.PaymentMethodID)) {
			return bisq.PaymentAccount{}, setupProblem(fmt.Sprintf("mapped Bisq account %s payment method %s does not match %s", id, account.PaymentMethodID, method),
				"The Bisq account linked to %s uses %s instead. Re-link the right Bisq account under Trading Accounts → Bisq.", displayMethod(method), account.PaymentMethodID)
		}
		if currency != "" && account.TradeCurrency != "" && !strings.EqualFold(account.TradeCurrency, currency) {
			return bisq.PaymentAccount{}, setupProblem(fmt.Sprintf("mapped Bisq account %s currency %s does not match %s", id, account.TradeCurrency, currency),
				"The Bisq account linked to %s trades %s, not %s. Re-link a %s account under Trading Accounts → Bisq.", displayMethod(method), account.TradeCurrency, currency, currency)
		}
		return account, nil
	}
	return bisq.PaymentAccount{}, setupProblem(fmt.Sprintf("mapped Bisq payment account %s is not present on the daemon", id),
		"The Bisq payment account linked to %s no longer exists in the Bisq daemon. Re-link an existing account under Trading Accounts → Bisq.", displayMethod(method))
}

func displayMethod(method string) string {
	if method == "" {
		return "the selected payment method"
	}
	return method
}

// minVolumeAsLong converts a major-unit fiat minimum to Bisq's 4-decimal
// VolumeAsLong integer without IEEE-754 Ceil overshoot (e.g. 113.28*1e4 =
// 1132800.0000000002 -> Ceil = 1132801) and clamps default 2-decimal rounded
// minimums (e.g. 5000051 -> 500.01 -> 5000100) to the quoted VolumeAsLong so an
// unchanged offer is never rejected by its own rounding.
func minVolumeAsLong(minFiatProceeds float64, quotedVolumeAsLong int64) int64 {
	if minFiatProceeds <= 0 {
		return 0
	}
	computed := int64(math.Round(minFiatProceeds * 1e4))
	if quotedVolumeAsLong > 0 {
		roundedQuoteFiat := bisq.FiatAmountFromVolumeAsLong(quotedVolumeAsLong)
		if math.Abs(minFiatProceeds-roundedQuoteFiat) <= 1e-9 && computed > quotedVolumeAsLong {
			return quotedVolumeAsLong
		}
	}
	return computed
}
