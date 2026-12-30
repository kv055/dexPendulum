package tradeflow

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

const (
	bisqActionPreTradeCheck = "pretrade_check"
	bisqActionSpotBuy       = "spot_buy"
	bisqActionOpenHedge     = "open_hedge"
	bisqActionCexWithdraw   = "cex_withdraw"
	bisqActionLNDFundBisq   = "lnd_fund_bisq"
	bisqActionTake          = "take"
	bisqActionRefillPool    = "refill_pool"
)

// BisqDaemonAdapter is the guarded Bisq v1 daemon surface required by the
// durable step driver.
type BisqDaemonAdapter interface {
	RequireGuardVersion(ctx context.Context) error
	RequireNetworkReady(ctx context.Context) error
	RequireFundingAddress(ctx context.Context, address string) error
	FundingAddressConfirmedSats(ctx context.Context, address string) (int64, error)
	GuardedTakeOffer(ctx context.Context, offerID string, params bisq.GuardedTakeOfferParams) (*bisq.Trade, error)
	FindTradeByOfferID(ctx context.Context, offerID string) (*bisq.Trade, error)
	GetCounterpartyPayment(ctx context.Context, tradeID string) (json.RawMessage, error)
}

type bisqWhitelistFetcher interface {
	WhitelistedBTCAddresses(ctx context.Context, provider string) ([]string, error)
}

type bisqCounterpartyFetcher interface {
	FetchCounterparty(ctx context.Context, exchange string, execution map[string]any) (json.RawMessage, error)
}

type labeledSendLookup interface {
	FindLabeledSend(ctx context.Context, address string, amountSat int64, label string) (string, bool, error)
}

type preparedFundingSender interface {
	labeledSendLookup
	lnd.TradeFunder
}

// ProductionBisqStepDriver binds bisqexec's durable action ledger to real
// Binance/CEX, LND, Bitcoin Core, and guarded Bisq v1 daemon adapters.
type ProductionBisqStepDriver struct {
	TF        *TradeFlow
	Bisq      BisqDaemonAdapter
	Whitelist bisqWhitelistFetcher
	Payments  bisqCounterpartyFetcher
}

type bisqPreTradeReceipt struct {
	HedgeAccount       *db.HedgeAccountIdentity `json:"hedge_account,omitempty"`
	Mode               string                   `json:"mode"`
	FundingAddress     string                   `json:"funding_address"`
	PaymentMethod      string                   `json:"payment_method,omitempty"`
	HedgeInstrument    string                   `json:"hedge_instrument,omitempty"`
	SpotAmountBTC      float64                  `json:"spot_amount_btc,omitempty"`
	LNDWithdrawAddress string                   `json:"lnd_withdraw_address,omitempty"`
	PoolTargetBTC      float64                  `json:"pool_target_btc,omitempty"`
	PlannedBuyBTC      float64                  `json:"planned_buy_btc,omitempty"`
}

type bisqSpotReceipt struct {
	OrderID       string                      `json:"order_id"`
	ClientOrderID string                      `json:"client_order_id"`
	FilledBTC     float64                     `json:"filled_btc"`
	WithdrawBTC   float64                     `json:"withdraw_btc"`
	Spot          *cexaccount.SpotOrderResult `json:"spot"`
	// ReviewReason marks a fill the trade cannot use. Only the hedge may follow,
	// sized to HedgeBTC (zero when below the venue minimum).
	ReviewReason string  `json:"review_reason,omitempty"`
	HedgeBTC     float64 `json:"hedge_btc,omitempty"`
}

type bisqHedgeReceipt struct {
	Venue         string                      `json:"venue"`
	OrderID       string                      `json:"order_id"`
	ClientOrderID string                      `json:"client_order_id"`
	Instrument    string                      `json:"instrument,omitempty"`
	Status        string                      `json:"status,omitempty"`
	Hedge         *cexaccount.HedgeOpenResult `json:"hedge"`
}

type bisqWithdrawReceipt struct {
	Provider        string  `json:"provider"`
	WithdrawalID    string  `json:"withdrawal_id"`
	ClientRequestID string  `json:"client_request_id"`
	Address         string  `json:"address"`
	AmountBTC       float64 `json:"amount_btc"`
}

type bisqLNDFundReceipt struct {
	TxID        string `json:"txid"`
	Address     string `json:"address"`
	AmountSat   uint64 `json:"amount_sat"`
	Label       string `json:"label"`
	SatPerVByte int64  `json:"sat_per_vbyte,omitempty"`
}

type bisqRefillReceipt struct {
	Status       string `json:"status"`
	SpotOrderID  string `json:"spot_order_id,omitempty"`
	WithdrawalID string `json:"withdrawal_id,omitempty"`
	Error        string `json:"error,omitempty"`
}

func (d *ProductionBisqStepDriver) Ready(ctx context.Context, order Order) error {
	ctx = cexaccount.WithSpotBinding(ctx, order.SpotBinding)
	if d == nil || d.TF == nil || d.TF.svc == nil || d.TF.store == nil || d.Bisq == nil || d.TF.chainSource == nil {
		return errors.New("bisq: production execution adapters are incomplete")
	}
	plan := order.BisqPlan
	if plan == nil || plan.Version != db.BisqExecutionVersion || plan.TotalToPaySats == 0 ||
		strings.TrimSpace(plan.FundingAddress) == "" || strings.TrimSpace(plan.PaymentAccountID) == "" ||
		plan.TradeAmountSats == 0 || plan.MaxWalletDebitSats == 0 || plan.MinVolumeAsLong <= 0 {
		return errors.New("bisq: valid v2 execution plan is required")
	}
	if err := d.Bisq.RequireGuardVersion(ctx); err != nil {
		return err
	}
	if err := d.Bisq.RequireNetworkReady(ctx); err != nil {
		return err
	}
	if err := d.Bisq.RequireFundingAddress(ctx, plan.FundingAddress); err != nil {
		return err
	}
	if cexaccount.NormalizeTradeMode(order.TradeMode) == cexaccount.TradeModeHedgelessDoubleCollateral {
		if _, ok := d.TF.svc.(hedgelessCEX); !ok {
			return errors.New("bisq: hedgeless CEX service is not configured")
		}
		if d.TF.hedgelessWallet == nil {
			return errors.New("bisq: LND wallet is not initialized for hedgeless funding")
		}
		if _, ok := d.TF.hedgelessWallet.(preparedFundingSender); !ok || plan.MaxFundingFeeSats == 0 {
			return errors.New("bisq: prepared LND funding and a positive absolute fee cap are required")
		}
		return nil
	}
	if _, ok := d.TF.svc.(withdrawalStatusService); !ok {
		return errors.New("bisq: CEX withdrawal status service is not configured")
	}
	if err := d.TF.svc.CheckHedgeInstrument(ctx, order.HedgeVenue, order.HedgeNotionalBTC); err != nil {
		return err
	}
	if d.Whitelist == nil {
		return errors.New("bisq: CEX withdrawal whitelist checker is not configured")
	}
	listed, err := d.Whitelist.WhitelistedBTCAddresses(ctx, order.Provider)
	if err != nil {
		return fmt.Errorf("bisq: check %s withdrawal whitelist: %w", order.Provider, err)
	}
	if !pretrade.AddressIsWhitelisted(plan.FundingAddress, listed) {
		return fmt.Errorf("bisq: designated funding address %s is not whitelisted on %s", plan.FundingAddress, order.Provider)
	}
	return nil
}

func (d *ProductionBisqStepDriver) Next(ctx context.Context, order Order, actions []db.BisqAction) (*BisqStep, error) {
	if d == nil || d.TF == nil || d.TF.svc == nil || d.TF.store == nil || d.Bisq == nil || d.TF.chainSource == nil {
		return nil, errors.New("bisq: production execution adapters are incomplete")
	}
	plan := order.BisqPlan
	if plan == nil || plan.Version != db.BisqExecutionVersion {
		return nil, errors.New("bisq: missing v2 execution plan")
	}
	if order.TransactionID == 0 {
		return nil, errors.New("bisq: transaction id is required")
	}
	byKind := make(map[string]db.BisqAction, len(actions))
	for _, a := range actions {
		byKind[a.Kind] = a
	}

	if cexaccount.NormalizeTradeMode(order.TradeMode) == cexaccount.TradeModeHedgelessDoubleCollateral {
		return d.nextHedgeless(ctx, order, plan, byKind)
	}
	return d.nextHedgefull(ctx, order, plan, byKind)
}

func (d *ProductionBisqStepDriver) nextHedgeless(ctx context.Context, order Order, plan *db.BisqExecutionPlan, byKind map[string]db.BisqAction) (*BisqStep, error) {
	preAction, preConfirmed := confirmedAction(byKind, bisqActionPreTradeCheck)
	if !preConfirmed {
		return d.hedgelessPreTradeStep(order, plan, true)
	}
	var pre bisqPreTradeReceipt
	if err := json.Unmarshal(preAction.Receipt, &pre); err != nil || pre.LNDWithdrawAddress == "" || pre.PlannedBuyBTC <= 0 {
		return nil, fmt.Errorf("bisq: unreadable hedgeless pretrade receipt")
	}
	if strings.TrimSpace(order.PaymentMethod) == "" && pre.PaymentMethod != "" {
		order.PaymentMethod = pre.PaymentMethod
	}
	if strings.TrimSpace(order.HedgeInstrument) == "" && pre.HedgeInstrument != "" {
		order.HedgeInstrument = pre.HedgeInstrument
	}

	fundAction, fundConfirmed := confirmedAction(byKind, bisqActionLNDFundBisq)
	if !fundConfirmed {
		step, err := d.lndFundBisqStep(order, plan)
		if err != nil {
			return nil, err
		}
		perform := step.Perform
		step.Perform = func(ctx context.Context, key string) (json.RawMessage, error) {
			if err := d.refreshPreTrade(ctx, order, pre, true); err != nil {
				return nil, err
			}
			return perform(ctx, key)
		}
		return step, nil
	}
	var fund bisqLNDFundReceipt
	if err := json.Unmarshal(fundAction.Receipt, &fund); err != nil || strings.TrimSpace(fund.TxID) == "" {
		return nil, fmt.Errorf("bisq: unreadable LND funding receipt")
	}

	take, takeConfirmed := confirmedAction(byKind, bisqActionTake)
	if !takeConfirmed {
		// If a take intent is already recorded, skip funding wait and let
		// bisqexec reconcile the recorded take directly.
		if _, hasTakeIntent := byKind[bisqActionTake]; !hasTakeIntent {
			ready, err := d.verifyOnChainFundingConfirmed(ctx, fund.TxID, plan.FundingAddress, plan.TotalToPaySats)
			if err != nil {
				return nil, err
			}
			if !ready {
				return nil, ErrBisqWaiting
			}
		}
		return d.bisqTakeStep(order, plan, true)
	}

	_, refillConfirmed := confirmedAction(byKind, bisqActionRefillPool)
	if !refillConfirmed {
		// A persisted take may predate these checks or have failed since the
		// last worker pass. Recheck before a new buy, never before reconciling
		// a refill that may already have spent funds.
		if _, started := byKind[bisqActionRefillPool]; !started {
			var receipt struct {
				TradeID     string `json:"trade_id"`
				DepositTxID string `json:"deposit_tx_id"`
			}
			if err := json.Unmarshal(take.Receipt, &receipt); err != nil || receipt.TradeID == "" || receipt.DepositTxID == "" {
				return nil, errors.New("bisq: missing funded take receipt")
			}
			active, err := d.Bisq.FindTradeByOfferID(ctx, order.OfferID)
			if err != nil {
				return nil, err
			}
			if active == nil || active.TradeID != receipt.TradeID || active.DepositTxID != receipt.DepositTxID {
				return nil, errors.New("bisq: open trade no longer matches take receipt")
			}
			if _, err := validateBisqTake(order, plan, active); err != nil {
				return nil, err
			}
			confirmations, err := d.TF.chainSource.TransactionConfirmations(ctx, active.DepositTxID)
			if err != nil || !db.WithdrawalConfirmationsMet(confirmations) {
				// The deadline bounds the take. The confirmed receipt still
				// owns this trade while deposit evidence is unavailable.
				if err != nil {
					slog.Warn("bisq: cannot verify escrow deposit", "transaction_id", order.TransactionID, "error", err)
				}
				if !plan.DeadlineAt.IsZero() && !time.Now().Before(plan.DeadlineAt) {
					d.TF.notifyNeedsReview(order.TransactionID, "bisq", "deposit_pending",
						"Bisq escrow deposit confirmation overdue",
						fmt.Sprintf("Trade %s has been taken. Check deposit %s. Monitoring continues and the refill is blocked.", receipt.TradeID, receipt.DepositTxID))
				}
				return nil, ErrBisqWaiting
			}
		}
		return d.hedgelessRefillStep(order, pre)
	}

	return nil, nil
}

func (d *ProductionBisqStepDriver) nextHedgefull(ctx context.Context, order Order, plan *db.BisqExecutionPlan, byKind map[string]db.BisqAction) (*BisqStep, error) {
	preAction, preConfirmed := confirmedAction(byKind, bisqActionPreTradeCheck)
	if !preConfirmed {
		return d.hedgefullPreTradeStep(order, plan, true)
	}
	var pre bisqPreTradeReceipt
	if err := json.Unmarshal(preAction.Receipt, &pre); err != nil || pre.SpotAmountBTC <= 0 {
		return nil, fmt.Errorf("bisq: unreadable hedgefull pretrade receipt")
	}
	if strings.TrimSpace(order.PaymentMethod) == "" && pre.PaymentMethod != "" {
		order.PaymentMethod = pre.PaymentMethod
	}
	if strings.TrimSpace(order.HedgeInstrument) == "" && pre.HedgeInstrument != "" {
		order.HedgeInstrument = pre.HedgeInstrument
	}

	order.HedgeAccount = pre.HedgeAccount
	spotAction, spotConfirmed := confirmedAction(byKind, bisqActionSpotBuy)
	if !spotConfirmed {
		// Price new submissions with the same floor as the fresh preflight.
		// Reconcile existing intents against their original admitted terms.
		if _, started := byKind[bisqActionSpotBuy]; !started {
			order.MinProfitMinor = max(order.MinProfitMinor, d.TF.minProfitMinor)
		}
		step, err := d.spotBuyStep(order, pre)
		if err != nil {
			return nil, err
		}
		perform := step.Perform
		step.Perform = func(ctx context.Context, key string) (json.RawMessage, error) {
			if err := d.refreshPreTrade(ctx, order, pre, false); err != nil {
				return nil, fmt.Errorf("%w: %w", cexaccount.ErrSpotNotSubmitted, err)
			}
			return perform(ctx, key)
		}
		return step, nil
	}
	var spot bisqSpotReceipt
	if err := json.Unmarshal(spotAction.Receipt, &spot); err != nil || spot.Spot == nil ||
		(spot.ReviewReason == "" && spot.WithdrawBTC <= 0) || (spot.ReviewReason != "" && spot.Spot.Execution == nil) {
		return nil, fmt.Errorf("bisq: unreadable spot buy receipt")
	}
	review := spot.ReviewReason != ""
	if review {
		if spot.HedgeBTC <= 0 {
			return nil, errors.New(unhedgedDetail(spot.ReviewReason, spot.Spot.Execution.FilledBTC, order.HedgeVenue))
		}
		order.HedgeNotionalBTC = spot.HedgeBTC
	}

	// Older runs may have recorded the fill before spend validation was
	// introduced. Check it before starting a new hedge. Always allow an
	// already submitted action to reconcile.
	if _, started := byKind[bisqActionOpenHedge]; !started && !review {
		if !spotMatchesOrder(spot.Spot, pre.SpotAmountBTC) {
			return nil, errors.New("bisq: stored fill does not match planned quantity")
		}
		amount, err := spotWithdrawal(spot.Spot, order)
		if err != nil {
			return nil, err
		}
		if !sameBTC(amount, spot.WithdrawBTC) {
			return nil, errors.New("bisq: stored withdrawal does not match net fill")
		}
	}

	hedgeAction, hedgeConfirmed := confirmedAction(byKind, bisqActionOpenHedge)
	if !hedgeConfirmed {
		return d.openHedgeStep(order, spot)
	}
	var hedge bisqHedgeReceipt
	if err := json.Unmarshal(hedgeAction.Receipt, &hedge); err != nil || hedge.Hedge == nil {
		return nil, fmt.Errorf("bisq: unreadable hedge receipt")
	}
	if review {
		// The executor parks the run, so nothing is withdrawn.
		return nil, errors.New(reviewHedgedDetail(spot.ReviewReason, spot.Spot.Execution.FilledBTC, hedge.Hedge.BTCNotional, order.HedgeVenue))
	}

	wdAction, wdConfirmed := confirmedAction(byKind, bisqActionCexWithdraw)
	if !wdConfirmed {
		return d.cexWithdrawStep(order, plan, spot, hedge)
	}
	var wd bisqWithdrawReceipt
	if err := json.Unmarshal(wdAction.Receipt, &wd); err != nil || strings.TrimSpace(wd.WithdrawalID) == "" {
		return nil, fmt.Errorf("bisq: unreadable withdrawal receipt")
	}

	_, takeConfirmed := confirmedAction(byKind, bisqActionTake)
	if !takeConfirmed {
		if _, hasTakeIntent := byKind[bisqActionTake]; !hasTakeIntent {
			ready, err := d.verifyCexWithdrawalConfirmed(ctx, order, plan, wd)
			if err != nil {
				return nil, err
			}
			if !ready {
				return nil, ErrBisqWaiting
			}
		}
		return d.bisqTakeStep(order, plan, false)
	}

	return nil, nil
}

func bisqPoolRequired(order Order, plan *db.BisqExecutionPlan) float64 {
	return math.Max(order.RequiredBTCLiquidity, (float64(max(plan.TotalToPaySats, plan.MaxWalletDebitSats))+float64(plan.MaxFundingFeeSats))/1e8)
}

func (d *ProductionBisqStepDriver) hedgelessPreTradeStep(order Order, plan *db.BisqExecutionPlan, persist bool) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"mode":            "hedgeless",
		"provider":        order.Provider,
		"funding_address": plan.FundingAddress,
		"total_to_pay":    plan.TotalToPaySats,
	})
	if err != nil {
		return nil, err
	}
	runCheck := func(ctx context.Context) (json.RawMessage, error) {
		if err := d.TF.requireCapabilities(ctx, order); err != nil {
			return nil, err
		}
		if err := d.TF.pinFiatAccount(ctx, &order); err != nil {
			return nil, err
		}
		var bindErr error
		ctx, bindErr = d.TF.bindSpot(ctx, &order)
		if bindErr != nil {
			return nil, bindErr
		}
		hc, ok := d.TF.svc.(hedgelessCEX)
		if !ok {
			return nil, errors.New("bisq: hedgeless CEX service is not configured")
		}
		if err := d.Bisq.RequireGuardVersion(ctx); err != nil {
			return nil, err
		}
		if err := d.Bisq.RequireNetworkReady(ctx); err != nil {
			return nil, err
		}
		if err := d.Bisq.RequireFundingAddress(ctx, plan.FundingAddress); err != nil {
			return nil, err
		}
		required := bisqPoolRequired(order, plan)
		preParams := pretrade.Params{
			Provider:                 order.Provider,
			FiatCurrency:             order.FiatCurrency,
			RequiredCapital:          bisqCapitalNeeded(order),
			RequiredBTCLiquidity:     required,
			PaymentMethod:            order.PaymentMethod,
			PaymentMethods:           order.PaymentMethods,
			Dex:                      "bisq",
			MarketSide:               normalizeMarketSide(order.MarketSide),
			Settlement:               "onchain_direct",
			TradeMode:                order.TradeMode,
			RoutingFeeAllowanceSat:   routingFeeLimit(order),
			LightningLiquiditySource: order.LightningLiquiditySource,
			QuotedReferencePrice:     quotedReferencePrice(order),
		}
		report, err := d.TF.svc.PreTradeCheck(ctx, preParams)
		if err != nil {
			return nil, fmt.Errorf("pre-trade check error: %w", err)
		}
		if passed, failed := preTradePassed(report, "onchain_direct"); !passed {
			return nil, fmt.Errorf("pre-trade checks failed: %s", strings.Join(failed, "; "))
		}
		lndAddr := strings.TrimSpace(report.LNDWithdrawAddress)
		if lndAddr == "" {
			return nil, errors.New("hedgeless pre-trade check returned no whitelisted LND address")
		}
		paymentMethod := strings.TrimSpace(order.PaymentMethod)
		if paymentMethod == "" {
			paymentMethod = strings.TrimSpace(report.ResolvedPaymentMethod)
		}
		plannedBuy, err := d.TF.plannedSpot(ctx, order, report)
		if err != nil {
			return nil, err
		}
		if err := d.TF.previewSpot(ctx, order, plannedBuy); err != nil {
			return nil, err
		}
		poolTarget, err := hc.LNDPoolBalanceBTC(ctx, "bisq")
		if err != nil {
			return nil, fmt.Errorf("capture LND pool target: %w", err)
		}
		if poolTarget+1e-12 < required {
			return nil, fmt.Errorf("LND pool changed after pre-trade check: available %.8f, required %.8f", poolTarget, required)
		}
		if persist {
			if err := mutateRow(d.TF.store, order.TransactionID, func(tx *db.Transaction) {
				tx.HubAddress = lndAddr
				tx.BTCPoolTargetBTC = poolTarget
				if tx.BTCPoolRefillStatus == "" {
					tx.BTCPoolRefillStatus = refillPending
				}
				if paymentMethod != "" && strings.TrimSpace(tx.PaymentMethod) == "" {
					tx.PaymentMethod = paymentMethod
				}
				meta, parseErr := db.ParseDexOfferCreation(tx.DexOfferCreation)
				if parseErr == nil {
					meta.LNDReceiveAddress = lndAddr
					if raw, mErr := db.MarshalDexOfferCreation(meta); mErr == nil {
						tx.DexOfferCreation = raw
					}
				}
			}); err != nil {
				return nil, fmt.Errorf("persist hedgeless pretrade state: %w", err)
			}
		}
		return json.Marshal(bisqPreTradeReceipt{
			Mode:               "hedgeless",
			FundingAddress:     plan.FundingAddress,
			PaymentMethod:      paymentMethod,
			LNDWithdrawAddress: lndAddr,
			PoolTargetBTC:      poolTarget,
			PlannedBuyBTC:      plannedBuy,
		})
	}
	return &BisqStep{
		Kind:    bisqActionPreTradeCheck,
		Request: req,
		Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {
			return runCheck(ctx)
		},
		Reconcile: func(ctx context.Context, _ db.BisqAction) (json.RawMessage, error) {
			return runCheck(ctx)
		},
	}, nil
}

func (d *ProductionBisqStepDriver) hedgefullPreTradeStep(order Order, plan *db.BisqExecutionPlan, persist bool) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"mode":            "hedgefull",
		"provider":        order.Provider,
		"hedge_venue":     order.HedgeVenue,
		"funding_address": plan.FundingAddress,
		"total_to_pay":    plan.TotalToPaySats,
	})
	if err != nil {
		return nil, err
	}
	runCheck := func(ctx context.Context) (json.RawMessage, error) {
		if err := d.TF.requireCapabilities(ctx, order); err != nil {
			return nil, err
		}
		if err := d.TF.pinFiatAccount(ctx, &order); err != nil {
			return nil, err
		}
		var bindErr error
		ctx, bindErr = d.TF.bindSpot(ctx, &order)
		if bindErr != nil {
			return nil, bindErr
		}
		if err := d.Bisq.RequireGuardVersion(ctx); err != nil {
			return nil, err
		}
		if err := d.Bisq.RequireNetworkReady(ctx); err != nil {
			return nil, err
		}
		if err := d.Bisq.RequireFundingAddress(ctx, plan.FundingAddress); err != nil {
			return nil, err
		}
		if d.Whitelist == nil {
			return nil, errors.New("CEX withdrawal whitelist checker is not configured")
		}
		listed, err := d.Whitelist.WhitelistedBTCAddresses(ctx, order.Provider)
		if err != nil {
			return nil, fmt.Errorf("check %s withdrawal whitelist: %w", order.Provider, err)
		}
		if !pretrade.AddressIsWhitelisted(plan.FundingAddress, listed) {
			return nil, fmt.Errorf("designated Bisq address %s is not whitelisted on %s", plan.FundingAddress, order.Provider)
		}
		hedgeInst := d.TF.resolveHedgeInstrument(ctx, order.HedgeVenue, order.HedgeInstrument)
		hedgeAcct, acctErr := d.TF.resolveHedgeAccount(ctx, order.HedgeVenue, order.HedgeAccount)
		if acctErr != nil {
			return nil, acctErr
		}
		order.HedgeAccount = hedgeAcct
		if err := d.TF.checkHedgeInstrument(ctx, order.HedgeVenue, hedgeInst, order.HedgeNotionalBTC, hedgeAcct); err != nil {
			return nil, err
		}
		preParams := pretrade.Params{
			Provider:                 order.Provider,
			FiatCurrency:             order.FiatCurrency,
			RequiredCapital:          bisqCapitalNeeded(order),
			RequiredBTCLiquidity:     order.RequiredBTCLiquidity,
			PaymentMethod:            order.PaymentMethod,
			PaymentMethods:           order.PaymentMethods,
			Dex:                      "bisq",
			MarketSide:               normalizeMarketSide(order.MarketSide),
			Settlement:               "onchain_direct",
			TradeMode:                order.TradeMode,
			HedgeVenue:               order.HedgeVenue,
			HedgeInstrument:          hedgeInst,
			HedgeAccount:             hedgeAcct,
			RoutingFeeAllowanceSat:   routingFeeLimit(order),
			LightningLiquiditySource: order.LightningLiquiditySource,
			QuotedReferencePrice:     quotedReferencePrice(order),
			HedgeNotionalBTC:         order.HedgeNotionalBTC,
			HedgeLeverage:            order.Leverage,
		}
		report, err := d.TF.svc.PreTradeCheck(ctx, preParams)
		if err != nil {
			return nil, fmt.Errorf("pre-trade check error: %w", err)
		}
		if passed, failed := preTradePassed(report, "onchain_direct"); !passed {
			return nil, fmt.Errorf("pre-trade checks failed: %s", strings.Join(failed, "; "))
		}
		paymentMethod := strings.TrimSpace(order.PaymentMethod)
		if paymentMethod == "" {
			paymentMethod = strings.TrimSpace(report.ResolvedPaymentMethod)
		}
		spotAmountBTC, err := d.TF.plannedSpot(ctx, order, report)
		if err != nil {
			return nil, err
		}
		if err := d.TF.previewSpot(ctx, order, spotAmountBTC); err != nil {
			return nil, err
		}
		if persist && paymentMethod != "" {
			_ = mutateRow(d.TF.store, order.TransactionID, func(tx *db.Transaction) {
				if strings.TrimSpace(tx.PaymentMethod) == "" {
					tx.PaymentMethod = paymentMethod
				}
			})
		}
		return json.Marshal(bisqPreTradeReceipt{
			Mode:            "hedgefull",
			FundingAddress:  plan.FundingAddress,
			PaymentMethod:   paymentMethod,
			HedgeInstrument: hedgeInst,
			HedgeAccount:    hedgeAcct,
			SpotAmountBTC:   spotAmountBTC,
		})
	}
	return &BisqStep{
		Kind:    bisqActionPreTradeCheck,
		Request: req,
		Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {
			return runCheck(ctx)
		},
		Reconcile: func(ctx context.Context, _ db.BisqAction) (json.RawMessage, error) {
			return runCheck(ctx)
		},
	}, nil
}

func (d *ProductionBisqStepDriver) lndFundBisqStep(order Order, plan *db.BisqExecutionPlan) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"address":              plan.FundingAddress,
		"amount_sat":           plan.TotalToPaySats,
		"max_funding_fee_sats": plan.MaxFundingFeeSats,
	})
	if err != nil {
		return nil, err
	}
	return &BisqStep{
		Kind:    bisqActionLNDFundBisq,
		Request: req,
		Perform: func(ctx context.Context, externalKey string) (json.RawMessage, error) {
			_, ok := d.TF.hedgelessWallet.(preparedFundingSender)
			if !ok || plan.MaxFundingFeeSats == 0 {
				return nil, errors.New("bisq: prepared LND funding and a positive absolute fee cap are required")
			}
			feeRate, err := d.TF.resolveHedgelessFeeRate(ctx)
			if err != nil {
				return nil, err
			}
			if err := markHedgelessFundingInitiated(d.TF.store, order.TransactionID, plan.FundingAddress); err != nil {
				return nil, err
			}
			if !plan.DeadlineAt.IsZero() {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, plan.DeadlineAt)
				defer cancel()
			}
			prepared, err := d.TF.fundPoolSpend(ctx, order.TransactionID, plan.FundingAddress, int64(plan.TotalToPaySats), int64(plan.MaxFundingFeeSats), feeRate, externalKey)
			if err != nil {
				return nil, fmt.Errorf("fund Bisq wallet: %w", err)
			}
			txid := prepared.TxID
			funding := &DEXFundingResult{FeeSat: int64(prepared.FeeSats),
				Exchange:    "bisq",
				Method:      "lnd_to_bisq_wallet",
				AmountBTC:   dexaccount.SatsToBTC(int64(plan.TotalToPaySats)),
				TxID:        txid,
				Destination: plan.FundingAddress,
				Status:      "funded",
			}
			if err := recordHedgelessFundingReceipt(d.TF.store, order.TransactionID, funding); err != nil {
				return nil, err
			}
			return json.Marshal(bisqLNDFundReceipt{
				TxID:        txid,
				Address:     plan.FundingAddress,
				AmountSat:   plan.TotalToPaySats,
				Label:       externalKey,
				SatPerVByte: feeRate,
			})
		},
		Reconcile: func(ctx context.Context, action db.BisqAction) (json.RawMessage, error) {
			sender, ok := d.TF.hedgelessWallet.(labeledSendLookup)
			if !ok {
				return nil, errors.New("labeled LND wallet lookup is unavailable")
			}
			txid, found, err := sender.FindLabeledSend(ctx, plan.FundingAddress, int64(plan.TotalToPaySats), action.ExternalKey)
			if err != nil {
				return nil, err
			}
			if !found || strings.TrimSpace(txid) == "" {
				return nil, fmt.Errorf("LND send with label %q not found in wallet history; refusing to auto-resend", action.ExternalKey)
			}
			tx, err := d.TF.store.GetTransaction(order.TransactionID)
			if err != nil {
				return nil, err
			}
			meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
			if err != nil {
				return nil, err
			}
			var fee int64
			// Legacy intents used the unique wallet label alone.
			if intent := meta.WalletFunding; intent != nil {
				if intent.TxID != txid || intent.Address != plan.FundingAddress || intent.AmountSat != int64(plan.TotalToPaySats) || intent.Label != action.ExternalKey || intent.FeeSat <= 0 || uint64(intent.FeeSat) > plan.MaxFundingFeeSats {
					return nil, errors.New("Bisq funding history differs from signed transaction")
				}
				fee = intent.FeeSat
			}
			funding := &DEXFundingResult{FeeSat: fee,
				Exchange:    "bisq",
				Method:      "lnd_to_bisq_wallet",
				AmountBTC:   dexaccount.SatsToBTC(int64(plan.TotalToPaySats)),
				TxID:        txid,
				Destination: plan.FundingAddress,
				Status:      "funded",
			}
			if err := recordHedgelessFundingReceipt(d.TF.store, order.TransactionID, funding); err != nil {
				return nil, err
			}
			return json.Marshal(bisqLNDFundReceipt{
				TxID:      txid,
				Address:   plan.FundingAddress,
				AmountSat: plan.TotalToPaySats,
				Label:     action.ExternalKey,
			})
		},
	}, nil
}

// This check runs only before a new commitment. Reconciliation must remain
// possible if the venue is now busy or the original quote has expired.
func (d *ProductionBisqStepDriver) refreshPreTrade(ctx context.Context, order Order, pre bisqPreTradeReceipt, hedgeless bool) error {
	var step *BisqStep
	var err error
	if hedgeless {
		step, err = d.hedgelessPreTradeStep(order, order.BisqPlan, false)
	} else {
		if _, pinned := d.TF.svc.(accountPinnedHedgeService); pinned && !pre.HedgeAccount.IsPinned() {
			return errors.New("missing admitted hedge account")
		}
		step, err = d.hedgefullPreTradeStep(order, order.BisqPlan, false)
	}
	if err != nil {
		return err
	}
	raw, err := step.Perform(ctx, "")
	if err != nil {
		return fmt.Errorf("refresh Bisq preflight: %w", err)
	}
	var fresh bisqPreTradeReceipt
	if err := json.Unmarshal(raw, &fresh); err != nil {
		return err
	}
	if fresh.Mode != pre.Mode || fresh.PaymentMethod != pre.PaymentMethod || fresh.FundingAddress != pre.FundingAddress ||
		fresh.HedgeInstrument != pre.HedgeInstrument || fresh.SpotAmountBTC != pre.SpotAmountBTC ||
		fresh.LNDWithdrawAddress != pre.LNDWithdrawAddress || fresh.PlannedBuyBTC != pre.PlannedBuyBTC || fresh.PoolTargetBTC != pre.PoolTargetBTC {
		return errors.New("Bisq preflight terms changed before commitment")
	}
	if gate, ok := d.TF.store.(FirstSpendGate); ok {
		return CheckFirstSpend(ctx, gate, order)
	}
	return nil
}

func (d *ProductionBisqStepDriver) spotBuyStep(order Order, pre bisqPreTradeReceipt) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"provider":        order.Provider,
		"fiat_currency":   order.FiatCurrency,
		"spot_amount_btc": pre.SpotAmountBTC,
	})
	if err != nil {
		return nil, err
	}
	clientOrderID := spotClientOrderID(order.TransactionID)
	finalizeSpot := func(ctx context.Context, spot *cexaccount.SpotOrderResult) (json.RawMessage, error) {
		if err := spot.Unfilled(); err != nil {
			return nil, err
		}
		if !terminalSpotFill(spot, pre.SpotAmountBTC) {
			return nil, fmt.Errorf("spot order on %s has no confirmed final fill matching %.8f BTC", order.Provider, pre.SpotAmountBTC)
		}
		if err := recordSpotBuy(d.TF.store, order.TransactionID, spot, spot.Execution.FilledBTC); err != nil {
			return nil, err
		}
		receipt := bisqSpotReceipt{
			OrderID:       spot.OrderID,
			ClientOrderID: clientOrderID,
			FilledBTC:     spot.Execution.FilledBTC,
			Spot:          spot,
		}
		withdrawBTC, err := checkSpotFill(spot, order, pre.SpotAmountBTC)
		if err != nil {
			receipt.ReviewReason = err.Error()
			if receipt.HedgeBTC, err = d.TF.reviewHedgeSize(ctx, order, spot, pre.SpotAmountBTC); err != nil {
				return nil, fmt.Errorf("%s. UNHEDGED: %.8f BTC: %w", receipt.ReviewReason, spot.Execution.FilledBTC, err)
			}
		} else {
			receipt.WithdrawBTC = withdrawBTC
		}
		return json.Marshal(receipt)
	}
	return &BisqStep{
		Kind:    bisqActionSpotBuy,
		Request: req,
		Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {

			budget, err := spotBudget(order, pre.SpotAmountBTC)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", cexaccount.ErrSpotNotSubmitted, err)
			}
			spot, err := d.TF.buyHedgedSpot(ctx, order, pre.SpotAmountBTC, pretrade.Params{
				SpotBudget:           budget,
				Provider:             order.Provider,
				FiatCurrency:         order.FiatCurrency,
				RequiredCapital:      order.RequiredCapital,
				PaymentMethod:        order.PaymentMethod,
				Dex:                  "bisq",
				MarketSide:           normalizeMarketSide(order.MarketSide),
				Settlement:           "onchain_direct",
				TradeMode:            order.TradeMode,
				SpotClientOrderID:    clientOrderID,
				QuotedReferencePrice: quotedReferencePrice(order),
			})
			if err != nil {
				return nil, err
			}
			return finalizeSpot(ctx, spot)
		},
		Reconcile: func(ctx context.Context, _ db.BisqAction) (json.RawMessage, error) {
			querier, ok := d.TF.svc.(spotOrderQuerier)
			if !ok {
				return nil, fmt.Errorf("spot order query is unavailable on %s; reconcile manually", order.Provider)
			}
			queried, err := querier.QuerySpotOrder(ctx, order.Provider, order.FiatCurrency, "", clientOrderID)
			if err != nil {
				return nil, fmt.Errorf("query spot order %s on %s: %w", clientOrderID, order.Provider, err)
			}
			return finalizeSpot(ctx, queried)
		},
	}, nil
}

func (d *ProductionBisqStepDriver) openHedgeStep(order Order, spot bisqSpotReceipt) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"venue":        order.HedgeVenue,
		"instrument":   order.HedgeInstrument,
		"side":         order.HedgeSide,
		"notional_btc": order.HedgeNotionalBTC,
		"leverage":     order.Leverage,
	})
	if err != nil {
		return nil, err
	}
	clientID := hedgeClientOrderID(order.TransactionID, 1)
	side := strings.ToLower(strings.TrimSpace(order.HedgeSide))
	return &BisqStep{
		Kind:    bisqActionOpenHedge,
		Request: req,
		Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {
			inst := d.TF.resolveHedgeInstrument(ctx, order.HedgeVenue, order.HedgeInstrument)
			order.HedgeInstrument = inst
			acct, acctErr := d.TF.resolveHedgeAccount(ctx, order.HedgeVenue, order.HedgeAccount)
			if acctErr != nil {
				return nil, fmt.Errorf("hedge account identity unknown on %s: %w", order.HedgeVenue, acctErr)
			}
			order.HedgeAccount = acct
			baseline, err := d.TF.flatHedgeBaseline(ctx, order.HedgeVenue, inst, acct)
			if err != nil {
				return nil, fmt.Errorf("hedge baseline unknown on %s: %w", order.HedgeVenue, err)
			}
			if err := recordHedgeAttempt(d.TF.store, order.TransactionID, db.HedgeAttemptMeta{
				Attempt:       1,
				ClientOrderID: clientID,
				Venue:         order.HedgeVenue,
				Instrument:    inst,
				Account:       acct,
				SizeBTC:       order.HedgeNotionalBTC,
			}); err != nil {
				return nil, err
			}
			hedge, err := d.TF.openHedgeOrder(ctx, order.HedgeVenue, inst, order.HedgeSide, order.HedgeNotionalBTC, order.Leverage, clientID, acct)
			if err != nil {
				return nil, err
			}
			if hedge == nil || strings.TrimSpace(hedge.OrderID) == "" {
				return nil, fmt.Errorf("hedge open on %s returned no order id", order.HedgeVenue)
			}
			if strings.TrimSpace(hedge.Instrument) != "" {
				inst = hedge.Instrument
				order.HedgeInstrument = inst
			}
			if hedge.Account != nil && hedge.Account.IsPinned() {
				acct = hedge.Account
				order.HedgeAccount = acct
			} else if acct != nil && acct.IsPinned() {
				hedge.Account = acct
			}
			_ = recordHedgeAttempt(d.TF.store, order.TransactionID, db.HedgeAttemptMeta{
				Attempt:       1,
				ClientOrderID: clientID,
				OrderID:       hedge.OrderID,
				Venue:         order.HedgeVenue,
				Instrument:    inst,
				Account:       acct,
			})
			if err := d.TF.confirmHedgeFill(ctx, order, side, baseline, clientID, hedge); err != nil {
				return nil, err
			}
			if err := recordHedge(d.TF.store, order.TransactionID, order, spot.Spot, hedge); err != nil {
				return nil, err
			}
			return json.Marshal(bisqHedgeReceipt{
				Venue:         hedge.Venue,
				OrderID:       hedge.OrderID,
				ClientOrderID: clientID,
				Instrument:    hedge.Instrument,
				Status:        hedge.Status,
				Hedge:         hedge,
			})
		},
		Reconcile: func(ctx context.Context, action db.BisqAction) (json.RawMessage, error) {
			inst := strings.TrimSpace(order.HedgeInstrument)
			if inst == "" && len(action.Request) > 0 {
				var reqMeta struct {
					Instrument string `json:"instrument"`
				}
				if json.Unmarshal(action.Request, &reqMeta) == nil {
					inst = strings.TrimSpace(reqMeta.Instrument)
				}
			}
			acct := order.HedgeAccount
			if (acct == nil || !acct.IsPinned()) && d.TF.store != nil && order.TransactionID > 0 {
				if row, err := d.TF.store.GetTransaction(order.TransactionID); err == nil {
					attempts := hedgeAttempts(row)
					for i := len(attempts) - 1; i >= 0; i-- {
						if attempts[i].Account != nil && attempts[i].Account.IsPinned() {
							acct = attempts[i].Account
							break
						}
					}
				}
			}
			status, err := d.TF.queryHedgeOrder(ctx, order.HedgeVenue, inst, "", clientID, acct)
			if err != nil {
				return nil, fmt.Errorf("query hedge order %s on %s: %w", clientID, order.HedgeVenue, err)
			}
			if !hedgeFillEnough(status, side, order.HedgeNotionalBTC) {
				if status != nil {
					switch strings.ToLower(strings.TrimSpace(status.Status)) {
					case "new", "pending", "open", "partially_filled":
						return nil, ErrBisqWaiting
					}
				}
				filled := 0.0
				if status != nil {
					filled = status.FilledBTC
				}
				return nil, fmt.Errorf("hedge order %s on %s is not confirmed filled (status=%s filled=%.8f)", clientID, order.HedgeVenue, deadStatus(status), filled)
			}
			posInst := strings.TrimSpace(status.Instrument)
			if posInst == "" {
				posInst = inst
			}
			live, liveErr := d.TF.liveHedgePosition(ctx, order.HedgeVenue, posInst, acct)
			if liveErr != nil {
				return nil, fmt.Errorf("verify live hedge position on %s after order %s filled: %w", order.HedgeVenue, status.OrderID, liveErr)
			}
			if live == nil || live.Side != side || !sameBTC(live.SizeBTC, status.FilledBTC) {
				return nil, fmt.Errorf("hedge order %s on %s filled %.8f BTC, but live position disagrees (%+v)", status.OrderID, order.HedgeVenue, status.FilledBTC, live)
			}
			if (acct == nil || !acct.IsPinned()) && live.Account != nil && live.Account.IsPinned() {
				acct = live.Account
			}
			hedge := &cexaccount.HedgeOpenResult{
				Venue:         order.HedgeVenue,
				Side:          order.HedgeSide,
				OrderID:       status.OrderID,
				ClientOrderID: clientID,
				Instrument:    status.Instrument,
				Account:       acct,
				Status:        status.Status,
				BTCNotional:   status.FilledBTC,
			}
			if err := recordHedge(d.TF.store, order.TransactionID, order, spot.Spot, hedge); err != nil {
				return nil, err
			}
			return json.Marshal(bisqHedgeReceipt{
				Venue:         hedge.Venue,
				OrderID:       hedge.OrderID,
				ClientOrderID: clientID,
				Instrument:    hedge.Instrument,
				Status:        hedge.Status,
				Hedge:         hedge,
			})
		},
	}, nil
}

func (d *ProductionBisqStepDriver) cexWithdrawStep(order Order, plan *db.BisqExecutionPlan, spot bisqSpotReceipt, hedge bisqHedgeReceipt) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"provider":   order.Provider,
		"address":    plan.FundingAddress,
		"amount_btc": spot.WithdrawBTC,
	})
	if err != nil {
		return nil, err
	}
	persistWD := func(withdrawalID, clientReqID, walletAddr string) (json.RawMessage, error) {
		if strings.TrimSpace(walletAddr) == "" {
			walletAddr = plan.FundingAddress
		}
		res := &Result{
			SpotBuy:   spot.Spot,
			Hedge:     hedge.Hedge,
			TradeMode: cexaccount.TradeModeHedgefullSingleCollateral,
			Withdrawal: &WithdrawalResult{
				Provider:        order.Provider,
				WithdrawalID:    withdrawalID,
				ClientRequestID: clientReqID,
				WalletAddress:   walletAddr,
				AmountBTC:       spot.WithdrawBTC,
				CexStatus:       "submitted",
			},
			TransactionID: order.TransactionID,
		}
		if err := recordWithdrawal(d.TF.store, order.TransactionID, order, spot.Spot, hedge.Hedge, res, plan.FundingAddress, "onchain_direct"); err != nil {
			return nil, err
		}
		return json.Marshal(bisqWithdrawReceipt{
			Provider:        order.Provider,
			WithdrawalID:    withdrawalID,
			ClientRequestID: clientReqID,
			Address:         plan.FundingAddress,
			AmountBTC:       spot.WithdrawBTC,
		})
	}
	return &BisqStep{
		Kind:    bisqActionCexWithdraw,
		Request: req,
		Perform: func(ctx context.Context, externalKey string) (json.RawMessage, error) {
			wd, err := d.TF.svc.WithdrawSpotToLND(ctx, order.Provider, spot.WithdrawBTC, plan.FundingAddress, externalKey)
			if err != nil {
				return nil, err
			}
			if wd == nil || strings.TrimSpace(wd.WithdrawalID) == "" {
				return nil, errors.New("missing withdrawal receipt")
			}
			clientReq := strings.TrimSpace(wd.ClientRequestID)
			if clientReq == "" {
				clientReq = externalKey
			}
			return persistWD(wd.WithdrawalID, clientReq, wd.WalletAddress)
		},
		Reconcile: func(ctx context.Context, action db.BisqAction) (json.RawMessage, error) {
			ws, err := d.TF.svc.WithdrawalAlreadySent(ctx, order.Provider, action.ExternalKey, spot.WithdrawBTC, plan.FundingAddress, withdrawalLookback)
			if err != nil {
				return nil, err
			}
			if ws == nil || strings.TrimSpace(ws.WithdrawalID) == "" {
				return nil, fmt.Errorf("withdrawal %q not found on %s; reconcile manually before retrying", action.ExternalKey, order.Provider)
			}
			return persistWD(ws.WithdrawalID, action.ExternalKey, ws.Address)
		},
	}, nil
}

func (d *ProductionBisqStepDriver) verifyOnChainFundingConfirmed(ctx context.Context, txid, address string, requiredSats uint64) (bool, error) {
	proof, err := d.TF.chainSource.ProveFunding(ctx, txid, address, requiredSats, 1)
	if errors.Is(err, bitcoin.ErrFundingUnconfirmed) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("verify funding tx %s: %w", txid, err)
	}
	if proof == nil || proof.Confirmations < 1 {
		return false, nil
	}
	if proof.AmountSats < requiredSats {
		return false, fmt.Errorf("funding tx %s delivered %d sats, need %d sats", txid, proof.AmountSats, requiredSats)
	}
	walletSats, err := d.Bisq.FundingAddressConfirmedSats(ctx, address)
	if err != nil {
		return false, fmt.Errorf("check Bisq wallet sync for %s: %w", address, err)
	}
	if uint64(walletSats) < requiredSats {
		// Bitcoin Core confirmed the tx, but the Bisq daemon wallet has not synced the block yet.
		return false, nil
	}
	if netErr := d.Bisq.RequireNetworkReady(ctx); netErr != nil {
		slog.Warn("bisq: waiting for daemon P2P/BTC/DAO sync before taking offer", "address", address, "err", netErr)
		return false, nil
	}
	return true, nil
}

func (d *ProductionBisqStepDriver) verifyCexWithdrawalConfirmed(ctx context.Context, order Order, plan *db.BisqExecutionPlan, wd bisqWithdrawReceipt) (bool, error) {
	statusSvc, ok := d.TF.svc.(withdrawalStatusService)
	if !ok {
		return false, errors.New("CEX withdrawal status service is not configured")
	}
	status, err := statusSvc.GetWithdrawalStatus(ctx, order.Provider, wd.WithdrawalID, wd.ClientRequestID)
	if err != nil {
		slog.Warn("bisq: transient withdrawal status lookup error", "transaction_id", order.TransactionID, "err", err)
		return false, nil
	}
	proof, err := cexaccount.VerifyWithdrawal(ctx, d.TF.chainSource, status, order.Provider, wd.WithdrawalID, status.TxHash, plan.FundingAddress, wd.AmountBTC)
	if errors.Is(err, cexaccount.ErrWithdrawalFailed) {
		return false, err
	}
	if err != nil {
		return false, err
	}
	if proof == nil || proof.Confirmations < 1 {
		return false, nil
	}
	if proof.AmountSats < plan.TotalToPaySats {
		return false, fmt.Errorf("withdrawal delivered %d sats to Bisq wallet, need %d sats before taking the offer", proof.AmountSats, plan.TotalToPaySats)
	}
	walletSats, err := d.Bisq.FundingAddressConfirmedSats(ctx, plan.FundingAddress)
	if err != nil {
		return false, fmt.Errorf("check Bisq wallet sync for %s: %w", plan.FundingAddress, err)
	}
	if uint64(walletSats) < plan.TotalToPaySats {
		return false, nil
	}
	if netErr := d.Bisq.RequireNetworkReady(ctx); netErr != nil {
		slog.Warn("bisq: waiting for daemon P2P/BTC/DAO sync before taking offer", "transaction_id", order.TransactionID, "err", netErr)
		return false, nil
	}
	_ = mutateRow(d.TF.store, order.TransactionID, func(tx *db.Transaction) {
		if tx.Status == db.StatusCexCryptoWithdrawalInitiated {
			tx.SetStatus(db.StatusCexCryptoWithdrawalArrived, "")
		}
		meta, parseErr := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if parseErr == nil && meta.BisqExecution != nil && meta.BisqExecution.Stage == db.BisqStageFundingInitiated {
			meta.BisqExecution.Stage = db.BisqStageFundingObserved
			if raw, mErr := db.MarshalDexOfferCreation(meta); mErr == nil {
				tx.DexOfferCreation = raw
			}
		}
	})
	return true, nil
}

// validateBisqTake applies the same checks to direct replies and crash recovery.
// The quote alone is never evidence that Bisq actually accepted the sale.
func validateBisqTake(order Order, plan *db.BisqExecutionPlan, trade *bisq.Trade) (float64, error) {
	if trade == nil || strings.TrimSpace(trade.TradeID) == "" || order.OfferID == "" || trade.OfferID != order.OfferID {
		return 0, errors.New("bisq: take does not identify the expected offer and trade")
	}
	if trade.HasFailed || strings.TrimSpace(trade.ErrorMessage) != "" || trade.InDispute() || trade.IsCompleted || trade.PayoutPublished() || trade.TradePeriodOver() {
		return 0, errors.New("bisq: failed, disputed, expired or closed trade requires review")
	}
	if trade.TradeAmountSats == 0 || trade.TradeAmountSats != plan.TradeAmountSats {
		return 0, fmt.Errorf("bisq: taken amount %d sats does not match confirmed %d sats", trade.TradeAmountSats, plan.TradeAmountSats)
	}
	volume := parseBisqVolumeAsLong(trade.TradeVolume)
	fields := strings.Fields(trade.TradeVolume)
	if volume <= 0 || volume < plan.MinVolumeAsLong || len(fields) > 2 || (len(fields) == 2 && !strings.EqualFold(fields[1], order.FiatCurrency)) {
		return 0, errors.New("bisq: missing or mismatched trade volume")
	}
	if trade.DepositTxID == "" {
		return 0, ErrBisqWaiting
	}
	if _, err := hex.DecodeString(trade.DepositTxID); err != nil || len(trade.DepositTxID) != 64 {
		return 0, errors.New("bisq: invalid escrow deposit transaction ID")
	}
	return bisq.FiatAmountFromVolumeAsLong(volume), nil
}

func (d *ProductionBisqStepDriver) bisqTakeStep(order Order, plan *db.BisqExecutionPlan, hedgeless bool) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"offer_id":              order.OfferID,
		"payment_account_id":    plan.PaymentAccountID,
		"amount_sats":           plan.TradeAmountSats,
		"max_wallet_debit_sats": plan.MaxWalletDebitSats,
		"min_volume_as_long":    plan.MinVolumeAsLong,
	})
	if err != nil {
		return nil, err
	}
	buildReceipt := func(ctx context.Context, trade *bisq.Trade) (json.RawMessage, error) {
		fiatAmount, err := validateBisqTake(order, plan, trade)
		if err != nil {
			return nil, err
		}
		execution := map[string]any{
			"exchange":           "bisq",
			"offer_id":           order.OfferID,
			"trade_id":           trade.TradeID,
			"trade":              trade,
			"requested_sats":     plan.TradeAmountSats,
			"trade_amount_sats":  trade.TradeAmountSats,
			"trade_price":        trade.TradePrice,
			"trade_volume":       trade.TradeVolume,
			"fiat_amount":        fiatAmount,
			"payment_account_id": plan.PaymentAccountID,
			"deposit_tx_id":      trade.DepositTxID,
		}
		// Best-effort capture counterparty fiat details + record trade amount /
		// direct relay details so downstream release & deposit return see exact state.
		var counterparty json.RawMessage
		if d.Payments != nil {
			if info, err := d.Payments.FetchCounterparty(ctx, "bisq", execution); err == nil && len(info) > 0 {
				counterparty = info
			}
		} else if raw, err := d.Bisq.GetCounterpartyPayment(ctx, trade.TradeID); err == nil && len(raw) > 0 {
			counterparty = raw
		}
		if err := mutateRow(d.TF.store, order.TransactionID, func(tx *db.Transaction) {
			if len(counterparty) > 0 && len(tx.CounterpartyPaymentInfo) == 0 {
				tx.CounterpartyPaymentInfo = counterparty
			}
			if hedgeless {
				tx.CexBitcoinAmount = order.BTCAmount
			} else if !db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) {
				relay, mErr := json.Marshal(db.CexToDexRelayDetails{
					TxID:           strings.TrimSpace(trade.DepositTxID),
					AmountSat:      int64(plan.TotalToPaySats),
					DepositAddress: plan.FundingAddress,
					PaymentMethod:  "direct",
					SentAt:         time.Now().UTC(),
				})
				if mErr == nil {
					tx.CexToDexWithdrawalTxDetails = relay
				}
			}
		}); err != nil {
			return nil, fmt.Errorf("bisq: persist take evidence: %w", err)
		}
		return json.Marshal(execution)
	}
	return &BisqStep{
		Kind:    bisqActionTake,
		Request: req,
		Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {
			if err := d.TF.pinFiatAccount(ctx, &order); err != nil {
				return nil, err
			}
			trade, err := d.Bisq.GuardedTakeOffer(ctx, order.OfferID, bisq.GuardedTakeOfferParams{
				PaymentAccountID:   plan.PaymentAccountID,
				AmountSats:         plan.TradeAmountSats,
				MaxWalletDebitSats: plan.MaxWalletDebitSats,
				MinVolumeAsLong:    plan.MinVolumeAsLong,
				DeadlineAt:         plan.DeadlineAt,
			})
			if err != nil {
				return nil, err
			}
			return buildReceipt(ctx, trade)
		},
		Reconcile: func(ctx context.Context, _ db.BisqAction) (json.RawMessage, error) {
			trade, err := d.Bisq.FindTradeByOfferID(ctx, order.OfferID)
			if err != nil {
				return nil, err
			}
			if trade == nil || strings.TrimSpace(trade.TradeID) == "" {
				return nil, fmt.Errorf("bisq: offer %s not found in daemon trades; reconcile manually before retrying", order.OfferID)
			}
			return buildReceipt(ctx, trade)
		},
	}, nil
}

func (d *ProductionBisqStepDriver) hedgelessRefillStep(order Order, pre bisqPreTradeReceipt) (*BisqStep, error) {
	req, err := json.Marshal(map[string]any{
		"provider":             order.Provider,
		"lnd_withdraw_address": pre.LNDWithdrawAddress,
		"planned_buy_btc":      pre.PlannedBuyBTC,
	})
	if err != nil {
		return nil, err
	}
	parkRefillOnly := func(cause error) (json.RawMessage, error) {
		slog.Error("bisq: hedgeless pool refill failed after Bisq take; keeping live Bisq trade active and parking refill for review",
			"transaction_id", order.TransactionID, "provider", order.Provider, "err", cause)
		if markErr := markHedgelessNeedsReview(d.TF.store, order.TransactionID, false); markErr != nil {
			slog.Error("bisq: failed to park refill status after refill error", "transaction_id", order.TransactionID, "err", markErr)
		}
		d.TF.notifyNeedsReview(order.TransactionID, order.Provider, "refill:"+refillNeedsReview,
			"Hedgeless BTC pool refill failed after Bisq trade",
			fmt.Sprintf("Bisq trade succeeded, but replacement spot/withdrawal on %s failed: %v", order.Provider, cause))
		return json.Marshal(bisqRefillReceipt{
			Status: refillNeedsReview,
			Error:  cause.Error(),
		})
	}
	return &BisqStep{
		Kind:    bisqActionRefillPool,
		Request: req,
		Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {
			preParams := pretrade.Params{
				Provider:             order.Provider,
				FiatCurrency:         order.FiatCurrency,
				RequiredCapital:      order.RequiredCapital,
				PaymentMethod:        order.PaymentMethod,
				Dex:                  "bisq",
				MarketSide:           normalizeMarketSide(order.MarketSide),
				Settlement:           "onchain_direct",
				TradeMode:            order.TradeMode,
				QuotedReferencePrice: quotedReferencePrice(order),
			}
			spot, wd, err := d.TF.startRefill(ctx, order.TransactionID, order, preParams, pre.LNDWithdrawAddress, pre.PlannedBuyBTC)
			if err != nil {
				// Never block FinishBisqRun / StatusDexPositionTaken for a live
				// funded Bisq trade: isolate the refill failure to BTCPoolRefillStatus.
				// The refill worker continues from the saved state or parks it.
				status := d.TF.refillStatus(order.TransactionID)
				slog.Error("bisq: hedgeless pool refill did not finish after Bisq take; keeping live Bisq trade active",
					"transaction_id", order.TransactionID, "provider", order.Provider, "refill_status", status, "err", err)
				return json.Marshal(bisqRefillReceipt{Status: status, Error: err.Error()})
			}
			rec := bisqRefillReceipt{Status: refillWithdrawalInitiated}
			if spot != nil {
				rec.SpotOrderID = spot.OrderID
			}
			if wd != nil {
				rec.WithdrawalID = wd.WithdrawalID
			}
			return json.Marshal(rec)
		},
		Reconcile: func(ctx context.Context, _ db.BisqAction) (json.RawMessage, error) {
			tx, err := d.TF.store.GetTransaction(order.TransactionID)
			if err != nil {
				return nil, err
			}
			switch tx.BTCPoolRefillStatus {
			case refillSpotBuyPending, refillSpotBought, refillWithdrawalInitiated, refillAwaitingDeposit, refillRestored, refillNeedsReview:
				// The refill worker continues from the recorded attempt.
				return json.Marshal(bisqRefillReceipt{Status: tx.BTCPoolRefillStatus})
			default:
				if len(decodeRefillDetails(tx.BTCPoolRefillDetails).Attempts) > 0 {
					return json.Marshal(bisqRefillReceipt{Status: tx.BTCPoolRefillStatus})
				}
				return parkRefillOnly(fmt.Errorf("hedgeless refill interrupted in state %q; reconcile replacement buy/withdrawal manually", tx.BTCPoolRefillStatus))
			}
		},
	}, nil
}

func confirmedAction(byKind map[string]db.BisqAction, kind string) (db.BisqAction, bool) {
	a, ok := byKind[kind]
	return a, ok && a.State == "confirmed"
}

func parseBisqVolumeAsLong(volume string) int64 {
	volume = strings.TrimSpace(volume)
	if volume == "" {
		return 0
	}
	fields := strings.Fields(volume)
	if len(fields) == 0 {
		return 0
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0
	}
	return int64(math.Round(value * 10000))
}
