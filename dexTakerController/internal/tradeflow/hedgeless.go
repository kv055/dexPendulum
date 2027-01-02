package tradeflow

import (
	"context"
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
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

const (
	hedgelessSatPerVByte      = int64(2)
	hedgelessOnChainConfTgt   = 2
	hedgelessMaxFeeSatPerVB   = int64(500)
	bisqFundingPollInterval   = 3 * time.Second
	bisqFundingPollTimeout    = 10 * time.Minute
	refillRecoveryGrace       = 3 * time.Minute
	defaultRoutingFeeLimitSat = int64(100)
)

type hedgelessFeeEstimator interface {
	EstimateFeeRate(ctx context.Context, confTarget int) (int64, error)
}

func (tf *TradeFlow) resolveHedgelessFeeRate(ctx context.Context) (int64, error) {
	if est, ok := tf.hedgelessWallet.(hedgelessFeeEstimator); ok {
		rate, err := est.EstimateFeeRate(ctx, hedgelessOnChainConfTgt)
		if err != nil {
			return 0, fmt.Errorf("estimate LND on-chain fee rate: %w", err)
		}
		if rate < 1 {
			rate = 1
		}
		if rate > hedgelessMaxFeeSatPerVB {
			return 0, fmt.Errorf("estimated on-chain fee rate %d sat/vB exceeds safety cap %d sat/vB", rate, hedgelessMaxFeeSatPerVB)
		}
		return rate, nil
	}
	return hedgelessSatPerVByte, nil
}

type hedgelessCEX interface {
	// MarketBuyBTCForRefill skips the liquidity-pool pre-check. That check has
	// already passed before funding, and must fail after the pool is spent.
	MarketBuyBTCForRefill(ctx context.Context, btcAmount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error)
	// LNDPoolBalanceBTC returns the form of liquidity consumed by this DEX:
	// confirmed on-chain BTC for Bisq/HodlHodl, and on-chain plus local channel
	// liquidity for RoboSats.
	LNDPoolBalanceBTC(ctx context.Context, dex string) (float64, error)
}

type activeRefillStore interface {
	GetActiveHedgelessRefills() ([]db.Transaction, error)
}

type withdrawalStatusService interface {
	GetWithdrawalStatus(ctx context.Context, rawProvider, withdrawalID, clientRequestID string) (*cexaccount.WithdrawalStatus, error)
}

type securityDepositReturnDetails struct {
	Method      string    `json:"method,omitempty"`
	Status      string    `json:"status,omitempty"`
	Destination string    `json:"destination,omitempty"`
	AmountBTC   float64   `json:"amount_btc,omitempty"`
	TxID        string    `json:"txid,omitempty"`
	Memo        string    `json:"memo,omitempty"`
	Attempts    int       `json:"attempts,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

// runHedgelessBid executes the double-collateral order:
//
//  1. reserve the singleton BTC pool and snapshot its pre-spend balance;
//  2. take/fund the DEX offer from LND immediately and save that;
//  3. start the refill, which buys the spent BTC and sends it back to LND.
//
// Steps 2 and 3 are intentionally the reverse of the hedgefull CEX-first flow.
// RunRefillWorker continues the refill after this request returns.
func (tf *TradeFlow) runHedgelessBid(ctx context.Context, order Order) (*Result, error) {
	if tf.store == nil {
		return nil, fmt.Errorf("tradeflow: hedgeless execution requires transaction persistence")
	}
	if tf.hedgelessDEX == nil || tf.hedgelessWallet == nil {
		return nil, fmt.Errorf("tradeflow: hedgeless DEX/LND execution is not configured")
	}
	hc, ok := tf.svc.(hedgelessCEX)
	if !ok {
		return nil, fmt.Errorf("tradeflow: hedgeless CEX refill service is not configured")
	}
	// Claim the idempotency key before the pool reservation check so a retried
	// key replays (or conflicts) instead of failing the reservation the first
	// attempt still holds. The claim is released unless the Started row below
	// binds it.
	claimedKey, replay, cerr := tf.claimExecutionKey(ctx, order)
	if cerr != nil || replay != nil {
		return replay, cerr
	}
	keyBound := false
	if claimedKey != "" {
		defer func() {
			if !keyBound {
				tf.releaseExecutionKey(ctx, claimedKey)
			}
		}()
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
	if rows, ok := tf.store.(activeRefillStore); ok {
		// Only one trade may spend from the shared LND pool at a time. The
		// database partial unique index enforces the same rule across processes;
		// this read provides a useful error before attempting the insert.
		active, err := rows.GetActiveHedgelessRefills()
		if err != nil {
			return nil, err
		}
		for _, row := range active {
			if order.TransactionID == 0 || row.ID != order.TransactionID {
				return nil, fmt.Errorf("tradeflow: hedgeless liquidity pool is reserved by transaction %d (%s)", row.ID, row.BTCPoolRefillStatus)
			}
		}
	}

	poolRequired := order.RequiredBTCLiquidity + dexaccount.SatsToBTC(order.ResolvedRoute.HubFundingFeeSats())
	if strings.EqualFold(order.Dex, "bisq") {
		if order.BisqPlan == nil || order.BisqPlan.MaxFundingFeeSats == 0 || order.BisqPlan.TotalToPaySats == 0 {
			return nil, errors.New("bisq: missing funding amount or absolute fee cap")
		}
		poolRequired = bisqPoolRequired(order, order.BisqPlan)
	}
	preTrade := pretrade.Params{
		Provider: order.Provider, FiatCurrency: order.FiatCurrency,
		RequiredCapital:      order.RequiredCapital,
		RequiredBTCLiquidity: poolRequired,
		PaymentMethod:        order.PaymentMethod, PaymentMethods: order.PaymentMethods,
		Dex: order.Dex, MarketSide: normalizeMarketSide(order.MarketSide), Settlement: order.ResolvedRouteSettlement(),
		TradeMode:                order.TradeMode,
		RoutingFeeAllowanceSat:   routingFeeLimit(order),
		LightningLiquiditySource: order.LightningLiquiditySource,
		QuotedReferencePrice:     quotedReferencePrice(order),
	}
	report, err := tf.svc.PreTradeCheck(ctx, preTrade)
	if err != nil {
		return nil, fmt.Errorf("tradeflow: pre-trade check error: %w", err)
	}
	// Even Bisq needs the whitelisted LND address for the replacement CEX
	// withdrawal. Its DEX funding destination is the Bisq wallet, but the new
	// spot BTC must still return to our LND pool.
	if passed, failed := preTradePassed(report, order.ResolvedRouteSettlement()); !passed {
		return nil, fmt.Errorf("tradeflow: pre-trade checks failed: %s", strings.Join(failed, "; "))
	}
	if strings.TrimSpace(report.LNDWithdrawAddress) == "" {
		return nil, fmt.Errorf("tradeflow: hedgeless pre-trade check returned no whitelisted LND address")
	}
	if strings.TrimSpace(order.PaymentMethod) == "" {
		order.PaymentMethod = strings.TrimSpace(report.ResolvedPaymentMethod)
		preTrade.PaymentMethod = order.PaymentMethod
	}

	if err := tf.pinFiatAccount(ctx, &order); err != nil {
		return nil, err
	}
	order.SwapOverheadSat = swapOverheadSat(report)
	plannedBuy, err := tf.plannedSpot(ctx, order, report)
	if err != nil {
		return nil, err
	}
	if order.ResolvedRoute.HubFundingFeeSats() > 0 {
		// Store the upper bound before touching escrow. Lot sizes may
		// change across a restart, even if the wallet debit did not.
		budget, err := spotBudget(order, plannedBuy)
		if err != nil {
			return nil, err
		}
		budget.QuantityBTC = plannedBuy
		order.PlannedSpot = &budget
	}
	if err := tf.previewSpot(ctx, order, plannedBuy); err != nil {
		return nil, err
	}
	poolTarget, err := hc.LNDPoolBalanceBTC(ctx, order.Dex)
	if err != nil {
		return nil, fmt.Errorf("tradeflow: capture LND pool target: %w", err)
	}
	if poolTarget+1e-12 < poolRequired {
		return nil, fmt.Errorf("tradeflow: LND pool changed after pre-trade check: available %.8f, required %.8f", poolTarget, poolRequired)
	}

	// Persist the reservation before the first wallet call. From this point on,
	// a crash leaves enough state for the worker/operator to see that the pool
	// may be in use instead of allowing another hedgeless trade to start.
	txID, err := createHedgelessRow(tf.store, order, poolTarget, report.LNDWithdrawAddress)
	if err != nil {
		return nil, fmt.Errorf("tradeflow: reserve hedgeless liquidity pool: %w", err)
	}
	if claimedKey != "" {
		if err := tf.bindExecution(ctx, claimedKey, txID, order.QuoteID); err != nil {
			_ = markHedgelessPreparationFailed(tf.store, txID, err.Error())
			return nil, &IdempotencyConflict{TransactionID: txID, Reason: err.Error()}
		}
		keyBound = true
	}

	// Detach irreversible wallet funding and replacement refill legs from the
	// inbound HTTP request context so a client or proxy timeout cannot cancel
	// funding or spot refill mid-flight. A venue may use 10 of these minutes to
	// wait for the buyer, and funding and refill must still fit afterwards.
	execCtx, cancelExec := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
	defer cancelExec()

	if err := tf.checkRoboStart(ctx, order); err != nil {
		return nil, err
	}
	if report.SwapRequired {
		reservationID := fmt.Sprintf("trade-%d", txID)
		queuedRobo := order.TransactionID > 0 && isRoboOrder(order)
		if tf.liquidity == nil {
			if queuedRobo {
				return nil, fmt.Errorf("%w: submarine swap execution is not configured", errRoboPreparationUnspent)
			}
			_ = markHedgelessPreparationFailed(tf.store, txID, "submarine swap is required but execution is not configured")
			return nil, fmt.Errorf("tradeflow: submarine swap is required but execution is not configured")
		}
		if err := tf.liquidity.EnsureOutbound(execCtx, reservationID, txID, report); err != nil {
			var prepErr *LiquidityPreparationError
			known := errors.As(err, &prepErr)
			if (known && prepErr.FundsMayHaveMoved) || (queuedRobo && !known) {
				_ = markLiquidityPreparationNeedsReview(tf.store, txID, err.Error())
				tf.notifyNeedsReview(txID, order.Dex, string(db.StatusLiquidityPreparationNeedsReview), "Hedgeless liquidity preparation needs review", err.Error())
			} else {
				if queuedRobo {
					return nil, fmt.Errorf("%w: %w", errRoboPreparationUnspent, err)
				}
				_ = tf.liquidity.Release(context.WithoutCancel(execCtx), reservationID)
				_ = markHedgelessPreparationFailed(tf.store, txID, err.Error())
			}
			return nil, fmt.Errorf("tradeflow: prepare RoboSats outbound liquidity: %w", err)
		}
		defer func() { _ = tf.liquidity.Release(context.WithoutCancel(execCtx), reservationID) }()
	}

	if order.QuoteID != "" && strings.EqualFold(order.Dex, "robosats") {
		if err := tf.markRoboSatsPrepared(execCtx, txID, report.SwapRequired); err != nil {
			return nil, err
		}
		return tf.resumeRoboSatsHedgeless(execCtx, txID, order)
	}
	funding, execution, err := tf.fundHedgelessDEX(execCtx, txID, order)
	if err != nil {
		_ = markHedgelessExecutionNeedsReview(tf.store, txID, err.Error())
		tf.notifyNeedsReview(txID, order.Dex, string(db.StatusHedgelessFundingNeedsReview), "Hedgeless DEX funding parked for manual review", err.Error())
		return nil, fmt.Errorf("tradeflow: hedgeless DEX funding needs review (transaction_id=%d): %w", txID, err)
	}
	if err := recordHedgelessDEXTaken(tf.store, txID, order, funding, execution); err != nil {
		// Take and funding both returned receipts; only the durable write failed.
		// Preserve that stronger safety fact even if the previous mutation did not
		// make the execution metadata visible to a subsequent repository read.
		_ = markDexTakenFundingNeedsReview(tf.store, txID, err.Error())
		tf.notifyNeedsReview(txID, order.Dex, string(db.StatusDexTakenFundingNeedsReview), "Hedgeless DEX take receipt persistence failed", err.Error())
		return nil, fmt.Errorf("tradeflow: persist hedgeless DEX funding (transaction_id=%d): %w", txID, err)
	}

	tf.startRefill(execCtx, txID)
	current, err := hc.LNDPoolBalanceBTC(execCtx, order.Dex)
	if err != nil {
		slog.Warn("tradeflow: cannot read the LND pool balance after the trade", "transaction_id", txID, "err", err)
	}
	result := &Result{TradeMode: order.TradeMode, DEXFunding: funding, TransactionID: txID}
	row, err := tf.store.GetTransaction(txID)
	if err != nil {
		slog.Warn("tradeflow: cannot read the refill state after the trade", "transaction_id", txID, "err", err)
		return result, nil
	}
	refill, _ := decodeRefillDetails(row.BTCPoolRefillDetails)
	result.SpotBuy, result.Withdrawal = refill.bought(), refill.withdrawal()
	result.PoolRefill = &PoolRefillResult{TargetBTC: poolTarget, CurrentBTC: current, Status: row.BTCPoolRefillStatus, Attempt: 1}
	return result, nil
}

func (tf *TradeFlow) fundHedgelessDEX(ctx context.Context, txID uint, order Order) (*DEXFundingResult, map[string]any, error) {
	exchange := strings.ToLower(strings.TrimSpace(order.Dex))
	if db.DexPlatformFromSlug(exchange) == db.DexBisq2 {
		return nil, nil, errHedgelessDEX(exchange)
	}
	amountSat := dexaccount.BTCToSats(order.RequiredBTCLiquidity)
	if order.BisqPlan != nil && order.BisqPlan.TotalToPaySats > 0 {
		amountSat = int64(order.BisqPlan.TotalToPaySats)
	}
	if amountSat <= 0 {
		return nil, nil, fmt.Errorf("invalid BTC funding amount")
	}

	if exchange == "bisq" {
		// Bisq differs from the other venues: an offer can only be taken after its
		// integrated wallet is funded. The required ordering is therefore
		// LND send -> observe Bisq balance -> take offer.
		resolver, ok := tf.directResolver.(directBalanceResolver)
		if !ok {
			return nil, nil, fmt.Errorf("bisq funding balance resolver is not configured")
		}
		address, err := resolver.DirectDestination(ctx, exchange)
		if err != nil {
			return nil, nil, err
		}
		if order.BisqPlan != nil && strings.TrimSpace(order.BisqPlan.FundingAddress) != "" {
			address = strings.TrimSpace(order.BisqPlan.FundingAddress)
		}
		baseline, err := resolver.DirectBalanceBTC(ctx, exchange, address)
		if err != nil {
			return nil, nil, fmt.Errorf("read Bisq funding balance: %w", err)
		}
		feeRate, err := tf.resolveHedgelessFeeRate(ctx)
		if err != nil {
			return nil, nil, err
		}
		if err := markHedgelessFundingInitiated(tf.store, txID, address); err != nil {
			return nil, nil, err
		}
		if order.BisqPlan == nil {
			return nil, nil, errors.New("bisq: missing funding plan")
		}
		prepared, err := tf.fundPoolSpend(ctx, txID, address, amountSat, int64(order.BisqPlan.MaxFundingFeeSats), feeRate, fmt.Sprintf("hedgeless-%d", txID))
		if err != nil {
			return nil, nil, fmt.Errorf("LND to Bisq wallet: %w", err)
		}
		funding := &DEXFundingResult{Exchange: exchange, Method: "lnd_to_bisq_wallet", AmountBTC: dexaccount.SatsToBTC(amountSat), TxID: prepared.TxID, FeeSat: int64(prepared.FeeSats), Destination: address, Status: "funded"}
		if err := recordHedgelessFundingReceipt(tf.store, txID, funding); err != nil {
			return nil, nil, fmt.Errorf("record Bisq wallet funding: %w", err)
		}
		if err := waitForBisqFunding(ctx, resolver, exchange, address, baseline+dexaccount.SatsToBTC(amountSat)); err != nil {
			return nil, nil, err
		}
		node, protocol := mostroOfferTransport(order.SelectedOffer)
		taken, err := tf.hedgelessDEX.Take(ctx, dexaccount.OfferInput{
			Exchange:           exchange,
			OfferID:            order.OfferID,
			BTCAmount:          order.BTCAmount,
			FiatAmount:         order.FiatAmount,
			RequestID:          uint64(txID),
			VenueNodePubKey:    node,
			ProtocolVersion:    protocol,
			PaymentAccountID:   hedgelessPaymentAccountID(order),
			MaxWalletDebitSats: hedgelessMaxWalletDebit(order),
			MinVolumeAsLong:    hedgelessMinVolume(order),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("take Bisq offer after wallet funding: %w", err)
		}
		if taken == nil || dexaccount.StringField(taken.Execution, "trade_id") == "" {
			return nil, nil, errors.New("missing Bisq take receipt after wallet funding")
		}
		if err := persistHedgelessExecution(tf.store, txID, taken.Execution); err != nil {
			return nil, nil, err
		}
		return funding, taken.Execution, nil
	}

	// HodlHodl, Peach and RoboSats create their deposit destination while
	// taking the offer, so their ordering is take offer -> resolve address/invoice -> fund.
	if exchange == "hodlhodl" || exchange == "peachbitcoin" {
		if err := recordTakeIntent(tf.store, txID, order); err != nil {
			return nil, nil, err
		}
	}
	taken, err := tf.hedgelessDEX.Take(ctx, robosatsOfferInput(order, txID))
	if err != nil {
		return nil, nil, fmt.Errorf("take %s offer: %w", exchange, err)
	}
	if taken == nil || len(taken.Execution) == 0 {
		return nil, nil, fmt.Errorf("missing take receipt for %s", exchange)
	}
	// Save the venue receipt before moving wallet funds. If funding fails, the
	// operator can still identify the already-taken DEX position.
	if err := persistHedgelessExecution(tf.store, txID, taken.Execution); err != nil {
		return nil, nil, err
	}
	if taken.Execution["robosats_funded"] == true {
		escrowBTC := math.Max(0, order.RequiredBTCLiquidity-order.SecurityDepositBTC)
		if v, ok := taken.Execution["amount_sat"].(int64); ok && v > 0 {
			escrowBTC = float64(v) / 1e8
		}
		if err := markHedgelessFundingInitiated(tf.store, txID, ""); err != nil {
			return nil, nil, err
		}
		funding := &DEXFundingResult{
			Exchange:    exchange,
			Method:      "lightning",
			AmountBTC:   escrowBTC,
			PaymentHash: dexaccount.StringField(taken.Execution, "payment_hash"),
			Status:      "funded",
		}
		return funding, taken.Execution, nil
	}
	address, invoice := strings.TrimSpace(taken.DepositAddress), strings.TrimSpace(taken.LNInvoice)
	if address == "" && invoice == "" {
		address, invoice, err = tf.awaitDeposit(ctx, txID, exchange, taken.Execution)
		if err != nil {
			return nil, nil, err
		}
		// The release later checks the escrow address. Save it before funding.
		if err := persistHedgelessExecution(tf.store, txID, taken.Execution); err != nil {
			return nil, nil, err
		}
	}
	if exchange == "hodlhodl" {
		volume, err := dexaccount.HodlFundingSats(taken.Execution, dexaccount.BTCToSats(order.BTCAmount))
		if err != nil {
			return nil, nil, err
		}
		// A liquidity reserve is not permission to increase escrow.
		// Require independent evidence for any additional collateral.
		deposit := dexaccount.BTCToSats(order.SecurityDepositBTC)
		if deposit > 0 && taken.Execution["security_deposit_sat"] != deposit {
			return nil, nil, errors.New("hodlhodl: no matching contract collateral")
		}
		amountSat = volume + deposit
		if amountSat > dexaccount.BTCToSats(order.RequiredBTCLiquidity) {
			return nil, nil, errors.New("hodlhodl: funding exceeds accepted liquidity")
		}
	}
	if exchange == "peachbitcoin" {
		amountSat = dexaccount.BTCToSats(order.BTCAmount)
		if taken.Execution["amount_sat"] != amountSat || order.SecurityDepositBTC != 0 {
			return nil, nil, errors.New("peach: contract funding does not match the approved sale")
		}
	}
	if err := markHedgelessFundingInitiated(tf.store, txID, address); err != nil {
		return nil, nil, err
	}
	if address != "" {
		feeRate, err := tf.resolveHedgelessFeeRate(ctx)
		if err != nil {
			return nil, nil, err
		}
		prepared, err := tf.fundPoolSpend(ctx, txID, address, amountSat, order.ResolvedRoute.HubFundingFeeSats(), feeRate, fmt.Sprintf("hedgeless-%d", txID))
		if err != nil {
			return nil, nil, err
		}
		txid := prepared.TxID
		funding := &DEXFundingResult{Exchange: exchange, Method: "onchain", AmountBTC: dexaccount.SatsToBTC(amountSat), FeeSat: int64(prepared.FeeSats), TxID: txid, Destination: address, Status: "funded"}
		return funding, taken.Execution, nil
	}
	if invoice != "" {
		decoder, ok := tf.hedgelessWallet.(invoiceDecoder)
		if !ok {
			_ = markDexTakenFundingNeedsReview(tf.store, txID, "RoboSats invoice decoder is not configured")
			return nil, nil, fmt.Errorf("RoboSats invoice decoder is not configured")
		}
		decoded, decodeErr := decoder.DecodeInvoice(ctx, invoice)
		if decodeErr != nil {
			_ = markDexTakenFundingNeedsReview(tf.store, txID, decodeErr.Error())
			return nil, nil, fmt.Errorf("decode RoboSats invoice: %w", decodeErr)
		}
		if err := validateRoboSatsInvoice(invoice, decoded, amountSat, time.Now()); err != nil {
			_ = markDexTakenFundingNeedsReview(tf.store, txID, err.Error())
			return nil, nil, err
		}
		_, err := tf.hedgelessWallet.PayInvoice(ctx, invoice, routingFeeLimit(order))
		if err != nil {
			return nil, nil, err
		}
		funding := &DEXFundingResult{Exchange: exchange, Method: "lightning", AmountBTC: order.RequiredBTCLiquidity, PaymentHash: decoded.PaymentHash, Status: "funded"}
		return funding, taken.Execution, nil
	}
	return nil, nil, fmt.Errorf("%s returned no funding destination", exchange)
}

// awaitDeposit asks where to send the BTC until the venue's contract may be
// funded. The venue ends the wait by returning another error. This trade holds
// the execution lock, so the refill worker cannot park it in the meantime.
func (tf *TradeFlow) awaitDeposit(ctx context.Context, txID uint, exchange string, execution map[string]any) (address, invoice string, err error) {
	for {
		address, invoice, err = tf.hedgelessDEX.ResolveDeposit(ctx, exchange, execution)
		if !errors.Is(err, dexaccount.ErrDepositPending) {
			return address, invoice, err
		}
		select {
		case <-ctx.Done():
			return "", "", fmt.Errorf("%w: %w", err, ctx.Err())
		case <-time.After(dexaccount.DepositRecheckInterval):
		}
		// A lost database connection also loses the lock. Never fund a trade that
		// somebody else has moved on since.
		tx, err := tf.store.GetTransaction(txID)
		if err != nil {
			return "", "", fmt.Errorf("recheck trade before funding: %w", err)
		}
		if tx.Status != db.StatusHedgelessTradeStarted {
			return "", "", fmt.Errorf("trade moved to %s while waiting for the buyer", tx.Status)
		}
	}
}

// fundPoolSpend saves the signed transaction identity before publishing.
// A failed publication has an ambiguous outcome and must never be resubmitted.
func (tf *TradeFlow) fundPoolSpend(ctx context.Context, id uint, address string, amount, maxFee, rate int64, label string) (*lnd.PreparedFunding, error) {
	wallet, ok := tf.hedgelessWallet.(lnd.TradeFunder)
	if !ok {
		return nil, errors.New("fee-capped trade funding unavailable")
	}
	return lnd.FundTrade(ctx, wallet, address, amount, maxFee, rate, label, func(p lnd.PreparedFunding) error {
		if tf.tradeLimitsConfigured && !((float64(p.AmountSats)+float64(p.FeeSats))/1e8 <= tf.maxTradeBTC) {
			return errors.New("prepared payment and fee exceed trade limit")
		}
		tx, err := tf.store.GetTransaction(id)
		if err != nil {
			return err
		}
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil {
			return err
		}
		if meta.WalletFunding != nil || db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) {
			return errors.New("wallet funding already attempted")
		}
		meta.WalletFunding = &db.WalletFundingIntent{Address: address, AmountSat: amount, FeeSat: int64(p.FeeSats), TxID: p.TxID, Label: label}
		tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
		if err != nil {
			return err
		}
		return tf.store.UpdateTransaction(tx)
	})
}

func mostroOfferTransport(raw []byte) (string, int) {
	protocol := 0
	var offer map[string]any
	if json.Unmarshal(raw, &offer) != nil {
		return "", protocol
	}
	node, _ := offer["venue_node_pubkey"].(string)
	if value, ok := offer["protocol_version"].(float64); ok && value > 0 {
		protocol = int(value)
	}
	return strings.TrimSpace(node), protocol
}

func stringFromOfferJSON(raw []byte, field string) string {
	var offer map[string]any
	if json.Unmarshal(raw, &offer) != nil {
		return ""
	}
	s, _ := offer[field].(string)
	return strings.TrimSpace(s)
}

func routingFeeLimit(order Order) int64 {
	if isRoboOrder(order) {
		return order.RoutingFeeAllowanceSat
	}
	if order.RoutingFeeAllowanceSat > 0 {
		return order.RoutingFeeAllowanceSat
	}
	return defaultRoutingFeeLimitSat
}

func hedgelessInterimTarget(poolTarget, securityDepositBTC float64) float64 {
	return math.Max(0, poolTarget-math.Max(0, securityDepositBTC))
}

func validateRoboSatsInvoice(invoice string, decoded *lnd.DecodedInvoice, preparedSat int64, now time.Time) error {
	if decoded == nil {
		return fmt.Errorf("RoboSats invoice decode returned no data")
	}
	lower := strings.ToLower(strings.TrimSpace(invoice))
	if !strings.HasPrefix(lower, "lnbc") {
		return fmt.Errorf("RoboSats invoice network is not Bitcoin mainnet")
	}
	amount, err := strconv.ParseInt(strings.TrimSpace(decoded.NumSatoshis), 10, 64)
	if err != nil || amount <= 0 {
		return fmt.Errorf("RoboSats invoice has invalid amount")
	}
	if amount > preparedSat {
		return fmt.Errorf("RoboSats invoice amount %d sats exceeds prepared balance %d sats", amount, preparedSat)
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(decoded.Timestamp), 10, 64)
	if err != nil {
		return fmt.Errorf("RoboSats invoice timestamp is invalid")
	}
	expiry, err := strconv.ParseInt(strings.TrimSpace(decoded.Expiry), 10, 64)
	if err != nil || expiry <= 0 {
		return fmt.Errorf("RoboSats invoice expiry is invalid")
	}
	if !time.Unix(ts, 0).Add(time.Duration(expiry) * time.Second).After(now) {
		return fmt.Errorf("RoboSats invoice is expired")
	}
	if strings.TrimSpace(decoded.Destination) == "" || strings.TrimSpace(decoded.PaymentHash) == "" {
		return fmt.Errorf("RoboSats invoice destination or payment hash is missing")
	}
	return nil
}

func markDexTakenFundingNeedsReview(store transactionStore, id uint, reason string) error {
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.SetStatus(db.StatusDexTakenFundingNeedsReview, reason)
		tx.TransactionComplete = false
	})
}

func markHedgelessPreparationFailed(store transactionStore, id uint, reason string) error {
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.SetStatus(db.StatusHedgelessPreparationFailed, reason)
		tx.BTCPoolRefillStatus = refillRestored
		tx.TransactionComplete = true
	})
}

func markLiquidityPreparationNeedsReview(store transactionStore, id uint, reason string) error {
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.SetStatus(db.StatusLiquidityPreparationNeedsReview, reason)
		tx.BTCPoolRefillStatus = refillNeedsReview
		tx.TransactionComplete = false
	})
}

func markHedgelessExecutionNeedsReview(store transactionStore, id uint, reason string) error {
	return mutateRow(store, id, func(tx *db.Transaction) {
		meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if meta.TakeIntent != nil || meta.Execution != nil || tx.Status == db.StatusDexTakenFundingNeedsReview {
			tx.SetStatus(db.StatusDexTakenFundingNeedsReview, reason)
		} else {
			tx.SetStatus(db.StatusHedgelessFundingNeedsReview, reason)
		}
		tx.BTCPoolRefillStatus = refillNeedsReview
		tx.TransactionComplete = false
	})
}

func hedgelessPaymentAccountID(order Order) string {
	if order.BisqPlan == nil {
		return ""
	}
	return order.BisqPlan.PaymentAccountID
}

func hedgelessMaxWalletDebit(order Order) uint64 {
	if order.BisqPlan == nil {
		return 0
	}
	return order.BisqPlan.MaxWalletDebitSats
}

func hedgelessMinVolume(order Order) int64 {
	if order.BisqPlan == nil {
		return 0
	}
	return order.BisqPlan.MinVolumeAsLong
}

func waitForBisqFunding(ctx context.Context, resolver directBalanceResolver, exchange, address string, wantBTC float64) error {
	// Compare against baseline+amount rather than the absolute amount. A reused
	// Bisq address may already hold BTC, which must not be mistaken for this send.
	deadline := time.NewTimer(bisqFundingPollTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(bisqFundingPollInterval)
	defer ticker.Stop()
	for {
		balance, err := resolver.DirectBalanceBTC(ctx, exchange, address)
		if err == nil && balance+1e-12 >= wantBTC {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("bisq wallet funding did not reach %.8f BTC before timeout", wantBTC)
		case <-ticker.C:
		}
	}
}

func createHedgelessRow(store transactionStore, order Order, poolTarget float64, lndAddress string) (uint, error) {
	// Keep the complete order snapshot: the background worker must be able to
	// resume without relying on request memory or recalculating historical costs.
	selected := order.SelectedOffer
	if len(selected) == 0 {
		selected, _ = json.Marshal(map[string]any{"offer_id": order.OfferID, "exchange": order.Dex})
	}
	snapshot, err := json.Marshal(order)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{
		SelectedOffer: selected, ResolvedRoute: order.ResolvedRoute, LNDReceiveAddress: lndAddress, TradeflowAt: &now,
		TradeflowOrder: snapshot, BisqExecution: order.BisqPlan,
	})
	if err != nil {
		return 0, err
	}
	tx := &db.Transaction{
		Direction: "bid", FiatAmount: order.FiatAmount, FiatCurrency: strings.ToUpper(strings.TrimSpace(order.FiatCurrency)),
		PaymentMethod: order.PaymentMethod, Cex: db.CexExchangeFromProvider(order.Provider), Dex: db.DexPlatformFromSlug(order.Dex),
		Status: db.StatusHedgelessTradeStarted, TradeMode: order.TradeMode, DexOfferID: order.OfferID,
		DexOfferCreation: meta, HubAddress: lndAddress, BTCPoolTargetBTC: poolTarget,
		BTCRequiredLiquidity: order.RequiredBTCLiquidity, BTCPoolRefillStatus: refillPending,
	}
	if tx.FiatCurrency == "" {
		tx.FiatCurrency = "EUR"
	}
	if order.TransactionID > 0 && strings.EqualFold(order.Dex, "robosats") {
		existing, err := store.GetTransaction(order.TransactionID)
		if err != nil {
			return 0, err
		}
		if !matchesRoboSatsAdmission(existing, order) {
			return 0, fmt.Errorf("RoboSats transaction is not awaiting initial preparation")
		}
		tx.DexOfferDBID = existing.DexOfferDBID
		tx.ID, tx.CreatedAt, tx.UpdatedAt = existing.ID, existing.CreatedAt, existing.UpdatedAt
		return tx.ID, store.UpdateTransaction(tx)
	}
	if order.TransactionID > 0 {
		existing, err := store.GetTransaction(order.TransactionID)
		if err != nil {
			return 0, err
		}
		if hasFinancialReceipt(existing) {
			return 0, fmt.Errorf("hedgeless transaction already has financial activity")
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

func recordTakeIntent(store transactionStore, id uint, order Order) error {
	tx, err := store.GetTransaction(id)
	if err != nil {
		return err
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	if meta.TakeIntent != nil || meta.Execution != nil || tx.Status != db.StatusHedgelessTradeStarted {
		return fmt.Errorf("verify previous take for %s offer %s", order.Dex, order.OfferID)
	}
	meta.TakeIntent = &db.VenueIntent{Exchange: order.Dex, Reference: order.OfferID, StartedAt: time.Now().UTC()}
	tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	return store.UpdateTransaction(tx)
}

func persistHedgelessExecution(store transactionStore, id uint, execution map[string]any) error {
	tx, err := store.GetTransaction(id)
	if err != nil {
		return err
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	meta.TakeIntent = nil
	meta.Execution = execution
	tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	return store.UpdateTransaction(tx)
}

func markHedgelessFundingInitiated(store transactionStore, id uint, destination string) error {
	return mutateRow(store, id, func(tx *db.Transaction) {
		tx.SetStatus(db.StatusHedgelessFundingInitiated, "")
		if strings.TrimSpace(destination) != "" {
			tx.DestinationAddress = strings.TrimSpace(destination)
		}
	})
}

func recordHedgelessFundingReceipt(store transactionStore, id uint, funding *DEXFundingResult) error {
	if funding == nil || funding.AmountBTC <= 0 || (strings.TrimSpace(funding.TxID) == "" && strings.TrimSpace(funding.PaymentHash) == "") {
		return fmt.Errorf("hedgeless funding receipt is required")
	}
	relay, err := json.Marshal(db.CexToDexRelayDetails{
		TxID: funding.TxID, PaymentHash: funding.PaymentHash,
		FeeSat: funding.FeeSat, AmountSat: dexaccount.BTCToSats(funding.AmountBTC), DepositAddress: funding.Destination,
		PaymentMethod: funding.Method, SentAt: time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	return mutateRow(store, id, func(tx *db.Transaction) { tx.CexToDexWithdrawalTxDetails = relay })
}

func recordHedgelessDEXTaken(store transactionStore, id uint, order Order, funding *DEXFundingResult, execution map[string]any) error {
	relay, err := json.Marshal(db.CexToDexRelayDetails{TxID: funding.TxID, PaymentHash: funding.PaymentHash, FeeSat: funding.FeeSat, AmountSat: dexaccount.BTCToSats(funding.AmountBTC), DepositAddress: funding.Destination, PaymentMethod: funding.Method, SentAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	return mutateRow(store, id, func(tx *db.Transaction) {
		meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
		meta.Execution = execution
		if meta.BisqExecution != nil {
			meta.BisqExecution.Stage = db.BisqStageTaken
		}
		tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
		tx.CexToDexWithdrawalTxDetails = relay
		tx.CexBitcoinAmount = order.BTCAmount
		if v, ok := execution["fiat_amount"].(float64); ok && v > 0 {
			tx.FiatAmount = v
		} else if order.BisqPlan != nil && order.BisqPlan.FiatAmount > 0 {
			tx.FiatAmount = order.BisqPlan.FiatAmount
		}
		tx.SetStatus(db.StatusDexPositionTaken, "")
		tx.DexOfferTaken = time.Now().UTC()
	})
}

// RunRefillWorker continues the one active refill, for every DEX. It buys and sends the
// BTC, checks the target after on-chain confirmation and parks unexplained shortfalls.
func (tf *TradeFlow) RunRefillWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		tf.runRefillOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (tf *TradeFlow) runRefillOnce(ctx context.Context) {
	rows, ok := tf.store.(activeRefillStore)
	if !ok {
		return
	}
	active, err := rows.GetActiveHedgelessRefills()
	if err != nil {
		return
	}
	// The unique database reservation normally yields one row. Iterating the
	// slice also lets deployments recover safely while the index migration is
	// being rolled out or repaired.
	for i := range active {
		if err := db.WithLockedTrade(ctx, tf.store, &active[i], func(fresh *db.Transaction) error {
			if fresh.BTCPoolRefillStatus == refillRestored {
				return nil
			}
			return tf.advanceRefill(ctx, fresh)
		}); err != nil {
			slog.Error("tradeflow: advance hedgeless pool refill", "transaction_id", active[i].ID, "err", err)
		}
	}
}

func (tf *TradeFlow) advanceRefill(ctx context.Context, tx *db.Transaction) error {
	hc, ok := tf.svc.(hedgelessCEX)
	if !ok || tx == nil {
		return nil
	}
	switch tx.Status {
	case db.StatusHedgelessTradeStarted, db.StatusHedgelessFundingInitiated:
		if db.BisqManaged(tx) || db.IsDurableRoboSats(tx) {
			return nil // Their own workers continue a trade that the DEX does not have yet.
		}
	}
	switch tx.Status {
	case db.StatusHedgelessTradeStarted:
		// A crash here may straddle liquidity preparation. Conservatively retain
		// the reservation until its durable swap state is reconciled.
		if time.Since(tx.UpdatedAt) >= refillRecoveryGrace {
			if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil && (meta.TakeIntent != nil || meta.Execution != nil) {
				reason := "Verify the venue take and wallet funding before continuing"
				if err := markHedgelessExecutionNeedsReview(tf.store, tx.ID, reason); err != nil {
					return err
				}
				tf.notifyNeedsReview(tx.ID, string(tx.Dex), string(db.StatusDexTakenFundingNeedsReview), "Hedgeless trade parked after recovery grace period", reason)
				return nil
			}
			reason := "liquidity preparation outcome remained ambiguous after the recovery grace period"
			if err := markLiquidityPreparationNeedsReview(tf.store, tx.ID, reason); err != nil {
				return err
			}
			tf.notifyNeedsReview(tx.ID, string(tx.Dex), string(db.StatusLiquidityPreparationNeedsReview), "Hedgeless liquidity preparation parked after grace period", reason)
			return nil
		}
		return nil
	case db.StatusHedgelessFundingInitiated:
		// This state straddles the initial DEX/LND funding side effect and must
		// never be recovered by automatically issuing a second payment.
		if time.Since(tx.UpdatedAt) >= refillRecoveryGrace {
			reason := "DEX funding outcome remained ambiguous after the recovery grace period"
			if err := markHedgelessExecutionNeedsReview(tf.store, tx.ID, reason); err != nil {
				return err
			}
			tf.notifyNeedsReview(tx.ID, string(tx.Dex), string(db.StatusHedgelessFundingNeedsReview), "Hedgeless funding parked after recovery grace period", reason)
			return nil
		}
		return nil
	case db.StatusLiquidityPreparationNeedsReview, db.StatusHedgelessFundingNeedsReview, db.StatusDexTakenFundingNeedsReview:
		return nil
	}
	parkRefillReview := func(detail string) error {
		// Only the refill stops. The sale on the DEX goes on.
		if err := mutateRow(tf.store, tx.ID, func(tx *db.Transaction) { tx.BTCPoolRefillStatus = refillNeedsReview }); err != nil {
			return err
		}
		tf.notifyNeedsReview(tx.ID, string(tx.Dex), refillAlerts+refillNeedsReview, "Hedgeless BTC pool refill requires manual review", detail)
		return nil
	}
	switch tx.BTCPoolRefillStatus {
	case refillPending, refillSpotBuyPending, refillSpotBought, refillWithdrawalInitiated, refillAwaitingDeposit:
	default:
		return nil
	}
	if tx.BTCPoolRefillStatus == refillPending && !dexHasBTC(tx.Status) {
		return nil
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return parkRefillReview(fmt.Sprintf("could not load hedgeless recovery context: %v", err))
	}
	details, err := decodeRefillDetails(tx.BTCPoolRefillDetails)
	if err != nil {
		return parkRefillReview(fmt.Sprintf("could not read the saved refill: %v", err))
	}
	switch tx.BTCPoolRefillStatus {
	case refillPending, refillSpotBuyPending, refillSpotBought:
		return tf.buyAndSend(ctx, tx, rc)
	case refillAwaitingDeposit:
		if details.SecurityDepositReturn == nil {
			return nil
		}
	}
	ctx = cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding)
	if err := tf.verifyAndRestorePool(ctx, tx, rc, hc); err != nil {
		switch {
		case errors.Is(err, errRefillPending):
			return nil
		case errors.Is(err, errRefillReview), errors.Is(err, cexaccount.ErrWithdrawalFailed):
			return parkRefillReview(err.Error())
		default:
			return err
		}
	}
	return nil
}

// Both operator reconciliation and automated recovery must prove the same
// purchase, withdrawal and collateral return. Neither may place a new order.
func (tf *TradeFlow) verifyAndRestorePool(ctx context.Context, tx *db.Transaction, rc *recoveryContext, hc hedgelessCEX) error {
	details, err := decodeRefillDetails(tx.BTCPoolRefillDetails)
	spot, wd := details.bought(), details.withdrawal()
	if err != nil || spot == nil || details.missing() > 0 || !strings.EqualFold(spot.Provider, rc.order.Provider) ||
		rc.lndAddr == "" || details.LNDAddress != rc.lndAddr || !positiveFinite(tx.BTCPoolTargetBTC) {
		return fmt.Errorf("%w: missing or inconsistent refill evidence", errRefillReview)
	}
	if wd == nil || wd.WithdrawalID == "" || !strings.EqualFold(wd.Provider, rc.order.Provider) || (wd.WalletAddress != "" && wd.WalletAddress != rc.lndAddr) {
		return fmt.Errorf("%w: unverified spot or withdrawal receipt", errRefillReview)
	}
	amount, err := spotWithdrawal(spot, rc.order)
	if err != nil || !sameBTC(amount, wd.AmountBTC) {
		return fmt.Errorf("%w: withdrawal does not match replacement purchase", errRefillReview)
	}
	statusSvc, ok := tf.svc.(withdrawalStatusService)
	if !ok {
		return fmt.Errorf("withdrawal verification unavailable")
	}
	status, err := statusSvc.GetWithdrawalStatus(ctx, rc.order.Provider, wd.WithdrawalID, wd.ClientRequestID)
	if err != nil {
		return err
	}
	if status == nil {
		return errRefillPending
	}
	proof, err := cexaccount.VerifyWithdrawal(ctx, tf.chainSource, status, rc.order.Provider, wd.WithdrawalID, "", rc.lndAddr, amount)
	if err != nil {
		return err
	}
	if proof == nil {
		return errRefillPending
	}
	returned, err := tf.depositReturned(ctx, tx, rc, details.SecurityDepositReturn, proof.TxID)
	if err != nil {
		return err
	}
	current, err := hc.LNDPoolBalanceBTC(ctx, rc.order.Dex)
	if err != nil {
		return err
	}
	target := tx.BTCPoolTargetBTC
	if !returned {
		target = hedgelessInterimTarget(target, rc.order.SecurityDepositBTC)
	}
	if !positiveFinite(current) || current+1e-8 < target {
		return fmt.Errorf("%w: pool balance %.8f BTC below target %.8f BTC", errRefillReview, current, target)
	}
	if !returned {
		if tx.BTCPoolRefillStatus == refillWithdrawalInitiated {
			tx.BTCPoolRefillStatus = refillAwaitingDeposit
			return tf.store.UpdateTransaction(tx)
		}
		return errRefillPending
	}
	// Update the exact version we verified. An intervening receipt or review
	// must invalidate the write rather than be overwritten by it.
	if deposit := details.SecurityDepositReturn; deposit != nil {
		deposit.Status = "returned"
		deposit.UpdatedAt = time.Now().UTC()
		tx.BTCPoolRefillDetails, err = json.Marshal(details)
		if err != nil {
			return err
		}
	}
	tx.BTCPoolRefillStatus = refillRestored
	if restorer, ok := tf.store.(interface {
		RestoreBisqPool(context.Context, *db.Transaction) error
	}); ok && tx.Dex == db.DexBisq {
		return restorer.RestoreBisqPool(ctx, tx)
	}
	return tf.store.UpdateTransaction(tx)
}

// An unrelated top-up can restore the total balance while collateral is
// still locked. Check the original hold or the actual return output.
func (tf *TradeFlow) depositReturned(ctx context.Context, tx *db.Transaction, rc *recoveryContext, ret *securityDepositReturnDetails, withdrawalTxID string) (bool, error) {
	depositSat := dexaccount.BTCToSats(rc.order.SecurityDepositBTC)
	if plan := rc.order.BisqPlan; plan != nil && (depositSat < 0 || uint64(depositSat) != plan.SecurityDepositSats) {
		return false, fmt.Errorf("%w: inconsistent Bisq deposit amount", errRefillReview)
	}
	if ret == nil {
		return rc.order.SecurityDepositBTC == 0, nil
	}
	if ret.Status == "pending" {
		return false, nil
	}
	if (ret.Status != "initiated" && ret.Status != "returned") || ret.LastError != "" ||
		tx.Status != db.StatusDexPositionReleased || ret.Destination != rc.lndAddr ||
		ret.Memo != fmt.Sprintf("hedgeless-deposit-return-%d", tx.ID) || !positiveFinite(rc.order.SecurityDepositBTC) {
		return false, fmt.Errorf("%w: invalid security deposit return receipt", errRefillReview)
	}
	switch strings.ToLower(rc.order.Dex) {
	case "bisq":
		if ret.Method != "bisq_withdraw_funds" {
			return false, fmt.Errorf("%w: missing Bisq withdrawal receipt", errRefillReview)
		}
	case "robosats":
		if tf.robo == nil || tf.robo.Wallet == nil || ret.Method != "robosats_automatic_bond_unlock" {
			return false, fmt.Errorf("%w: cannot verify RoboSats bond", errRefillReview)
		}
		session, err := tf.robo.Progress(ctx, uint64(tx.ID))
		if err != nil {
			return false, err
		}
		if session == nil || !session.Funded || session.Request.RequestID != uint64(tx.ID) {
			return false, fmt.Errorf("%w: missing funded RoboSats session", errRefillReview)
		}
		bond := session.Payments["bond"]
		if bond == nil || bond.Purpose != "bond" || !bond.Submitted || bond.Status != "IN_FLIGHT" ||
			bond.Hash == "" || bond.AmountSat <= 0 || bond.AmountSat > depositSat {
			return false, fmt.Errorf("%w: missing locked RoboSats bond", errRefillReview)
		}
		status, err := tf.robo.Wallet.TrackHoldPayment(ctx, bond.Hash)
		if err != nil {
			return false, err
		}
		switch status {
		case "FAILED": // The original hold was cancelled and its funds unlocked.
			return true, nil
		case "IN_FLIGHT":
			return false, nil
		default:
			return false, fmt.Errorf("%w: RoboSats bond status %q", errRefillReview, status)
		}
	case "mostro":
		if ret.Method != "mostro_bond_cancellation_verified" {
			return false, fmt.Errorf("%w: missing Mostro bond cancellation", errRefillReview)
		}
		return true, nil
	}
	if ret.TxID == "" || strings.EqualFold(ret.TxID, withdrawalTxID) {
		return false, fmt.Errorf("%w: missing distinct deposit return transaction", errRefillReview)
	}
	minimum := depositSat
	if plan := rc.order.BisqPlan; plan != nil {
		// Bisq withdraws the deposit net of the budgeted return miner fee.
		fee := max(plan.MiningFeeSats, plan.MaxFundingFeeSats)
		if minimum <= 0 || fee >= uint64(minimum) {
			return false, fmt.Errorf("%w: invalid deposit fee allowance", errRefillReview)
		}
		minimum -= int64(fee)
	}
	if minimum <= 0 {
		return false, fmt.Errorf("%w: invalid deposit amount", errRefillReview)
	}
	proof, err := tf.chainSource.ProveFunding(ctx, ret.TxID, rc.lndAddr, uint64(minimum), 1)
	if errors.Is(err, bitcoin.ErrFundingUnconfirmed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if proof == nil || !strings.EqualFold(proof.TxID, ret.TxID) || proof.Address != rc.lndAddr || proof.Confirmations < 1 || proof.AmountSats < uint64(minimum) {
		return false, fmt.Errorf("%w: invalid deposit output", errRefillReview)
	}
	return true, nil
}

// ReconcilePoolRefill rechecks a parked refill without changing the DEX status.
func (tf *TradeFlow) ReconcilePoolRefill(ctx context.Context, transactionID uint) (*db.Transaction, error) {
	if tf.store == nil {
		return nil, fmt.Errorf("tradeflow: transaction store is not configured")
	}
	unlock, err := tf.store.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	tx, err := tf.store.GetTransaction(transactionID)
	if err != nil {
		return nil, err
	}
	if tx.TradeMode != cexaccount.TradeModeHedgelessDoubleCollateral {
		return nil, fmt.Errorf("tradeflow: transaction %d is not hedgeless", transactionID)
	}
	if tx.BTCPoolRefillStatus != refillNeedsReview {
		return nil, fmt.Errorf("tradeflow: transaction %d is not awaiting pool reconciliation", transactionID)
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return nil, err
	}
	hc, ok := tf.svc.(hedgelessCEX)
	if !ok {
		return nil, fmt.Errorf("tradeflow: LND pool balance service is not configured")
	}
	ctx = cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding)
	if err := tf.verifyAndRestorePool(ctx, tx, rc, hc); err != nil {
		return nil, err
	}
	return tf.store.GetTransaction(tx.ID)
}
