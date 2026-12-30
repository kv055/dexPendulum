package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/dexrelay"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

type fakeBisqDaemon struct {
	guardErr       error
	networkErr     error
	addrErr        error
	walletSats     int64
	takeCalls      int
	takeTrade      *bisq.Trade
	takeErr        error
	lastTakeParams bisq.GuardedTakeOfferParams
	foundTrade     *bisq.Trade
	counterparty   json.RawMessage
}

func (f *fakeBisqDaemon) RequireGuardVersion(context.Context) error { return f.guardErr }
func (f *fakeBisqDaemon) RequireNetworkReady(context.Context) error { return f.networkErr }
func (f *fakeBisqDaemon) RequireFundingAddress(context.Context, string) error {
	return f.addrErr
}
func (f *fakeBisqDaemon) FundingAddressConfirmedSats(context.Context, string) (int64, error) {
	return f.walletSats, nil
}
func (f *fakeBisqDaemon) GuardedTakeOffer(_ context.Context, _ string, params bisq.GuardedTakeOfferParams) (*bisq.Trade, error) {
	f.takeCalls++
	f.lastTakeParams = params
	if f.takeErr != nil {
		return nil, f.takeErr
	}
	return f.takeTrade, nil
}
func (f *fakeBisqDaemon) FindTradeByOfferID(context.Context, string) (*bisq.Trade, error) {
	return f.foundTrade, nil
}
func (f *fakeBisqDaemon) GetCounterpartyPayment(context.Context, string) (json.RawMessage, error) {
	return f.counterparty, nil
}

type fakeBisqWhitelist struct{ addrs []string }

func (w fakeBisqWhitelist) WhitelistedBTCAddresses(context.Context, string) ([]string, error) {
	return w.addrs, nil
}

type fakeLabeledWallet struct {
	fakeHedgelessWallet
	lastAddr   string
	lastAmount int64
	lastLabel  string
	sendTxID   string
	sendErr    error
	foundTxID  string
	found      bool
}

func (w *fakeLabeledWallet) SendOnChainWithLabel(_ context.Context, addr string, amount, _ int64, label string) (string, error) {
	w.sendCalls++
	w.lastAddr = addr
	w.lastAmount = amount
	w.lastLabel = label
	if w.sendErr != nil {
		return "", w.sendErr
	}
	if w.sendTxID != "" {
		return w.sendTxID, nil
	}
	return strings.Repeat("a", 64), nil
}

func (w *fakeLabeledWallet) FindLabeledSend(context.Context, string, int64, string) (string, bool, error) {
	return w.foundTxID, w.found, nil
}

type fakePreparedFundingWallet struct {
	fakeLabeledWallet
	prepareDeadline time.Time
	publishDeadline time.Time
	leaseDuration   time.Duration
}

func (w *fakePreparedFundingWallet) PrepareFunding(_ context.Context, addr string, amount, _ uint64, _ uint64, deadline time.Time) (*lnd.PreparedFunding, error) {
	w.prepareDeadline = deadline
	leaseExpires := time.Now().Add(w.leaseDuration)
	if leaseExpires.Unix() <= deadline.Unix() {
		return nil, errors.New("funding input lease does not cover execution deadline")
	}
	return &lnd.PreparedFunding{TxID: strings.Repeat("d", 64), Address: addr, AmountSats: amount, FeeSats: 1000}, nil
}

func (w *fakePreparedFundingWallet) PublishPreparedFundingWithLabel(_ context.Context, prepared lnd.PreparedFunding, label string, deadline time.Time) error {
	w.publishDeadline = deadline
	w.lastAddr = prepared.Address
	w.lastAmount = int64(prepared.AmountSats)
	w.lastLabel = label
	return nil
}

type fakeBisqChainSource struct {
	proof *bitcoin.FundingProof
	err   error
	confs int
}

func (c *fakeBisqChainSource) ProveFunding(_ context.Context, txid, address string, _ uint64, _ int64) (*bitcoin.FundingProof, error) {
	if c.err != nil {
		return nil, c.err
	}
	if c.proof != nil {
		return c.proof, nil
	}
	return &bitcoin.FundingProof{TxID: txid, Address: address, AmountSats: 1_160_000, Confirmations: 1}, nil
}

func (c *fakeBisqChainSource) TransactionConfirmations(context.Context, string) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	if c.confs != 0 {
		return c.confs, nil
	}
	return 1, nil
}

type fakeBisqCexService struct {
	*hedgelessFakeService
	queriedSpot  *cexaccount.SpotOrderResult
	queriedHedge *cexaccount.HedgeOrderStatus
	wdStatus     *cexaccount.WithdrawalStatus
	wdSent       *cexaccount.WithdrawalStatus
	refillErr    error
}

func (s *fakeBisqCexService) MarketBuyBTCForRefill(ctx context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	if s.refillErr != nil {
		return nil, s.refillErr
	}
	return s.hedgelessFakeService.MarketBuyBTCForRefill(ctx, amount, p)
}

func (s *fakeBisqCexService) QueryHedgeOrder(context.Context, string, string, string) (*cexaccount.HedgeOrderStatus, error) {
	return s.queriedHedge, nil
}

func (s *fakeBisqCexService) QuerySpotOrder(context.Context, string, string, string, string) (*cexaccount.SpotOrderResult, error) {
	if s.queriedSpot != nil {
		return s.queriedSpot, nil
	}
	return s.spotResult, nil
}

func (s *fakeBisqCexService) GetWithdrawalStatus(context.Context, string, string, string) (*cexaccount.WithdrawalStatus, error) {
	return s.wdStatus, nil
}

func (s *fakeBisqCexService) WithdrawalAlreadySent(context.Context, string, string, float64, string, time.Duration) (*cexaccount.WithdrawalStatus, error) {
	return s.wdSent, nil
}

type poolReleaseFakeStore struct {
	*fakeStore
	releasedPoolIDs []uint
}

func (s *poolReleaseFakeStore) RestoreBisqPool(_ context.Context, tx *db.Transaction) error {
	s.releasedPoolIDs = append(s.releasedPoolIDs, tx.ID)
	return s.UpdateTransaction(tx)
}

func sampleBisqPlan() *db.BisqExecutionPlan {
	return &db.BisqExecutionPlan{
		Version:             db.BisqExecutionVersion,
		QuoteID:             "q-bisq-1",
		Stage:               db.BisqStageAccepted,
		PaymentAccountID:    "acct-sepa-1",
		FundingAddress:      "bc1qbisqdesignated",
		TradeAmountSats:     1_000_000,
		SecurityDepositSats: 150_000,
		TakerFeeSats:        8_000,
		MiningFeeSats:       2_000,
		TotalToPaySats:      1_160_000,
		Volume:              "550.00 EUR",
		VolumeAsLong:        5_500_000,
		FiatAmount:          550,
		MaxWalletDebitSats:  1_160_000,
		MaxCexFiatSpend:     700,
		MaxFundingFeeSats:   400,
		MinFiatProceeds:     550,
		MinVolumeAsLong:     5_500_000,
		DeadlineAt:          time.Now().Add(30 * time.Minute),
	}
}

func TestProductionBisqDriverHedgefullFullCycleAndReconciliation(t *testing.T) {
	store := newFakeStore()
	plan := sampleBisqPlan()
	plan.MaxFundingFeeSats = 2_500
	order := Order{
		Provider:             "binance",
		MarketSide:           "bid",
		BTCAmount:            0.01,
		FiatCurrency:         "EUR",
		RequiredCapital:      700,
		RequiredBTCLiquidity: 0.0116,
		SecurityDepositBTC:   0.0015,
		HedgeVenue:           "binance_futures",
		HedgeSide:            "short",
		HedgeNotionalBTC:     0.01,
		Leverage:             5,
		OfferID:              "bisq-offer-1",
		Dex:                  "bisq",
		FiatAmount:           550,
		PaymentMethod:        "SEPA",
		TradeMode:            cexaccount.TradeModeHedgefullSingleCollateral,
		ResolvedRoute: &ResolvedRoute{
			CostInputs: db.RouteCostInputs{ReferencePrice: 50000}, TotalCostBTC: 0.0004, NetPremiumPercent: 6,
			ConfigVersion: 1, SnapshotRevision: 1, ResolvedAt: time.Now().UTC().Format(time.RFC3339),
			TradeMode: cexaccount.TradeModeHedgefullSingleCollateral, TargetDirection: "bid", MarketSide: "bid",
			Provider: "binance", Settlement: "onchain_direct", FiatCurrency: "EUR", FiatAmount: 550,
			BTCAmount: 0.01, RequiredCapital: 700, HedgeVenue: "binance_futures", HedgeSide: "short",
			HedgeNotional: 0.01, Leverage: 5,
		},
		BisqPlan: plan,
	}
	meta, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{BisqExecution: plan, ResolvedRoute: order.ResolvedRoute})
	tx := &db.Transaction{Dex: db.DexBisq, TradeMode: order.TradeMode, Status: db.StatusCexTradeflowStarted, DexOfferCreation: meta}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	order.TransactionID = tx.ID

	baseSvc := hedgelessService()
	baseSvc.spotResult = &cexaccount.SpotOrderResult{
		Provider: "binance", OrderID: "spot-1", Status: "filled", RequestedBTC: 0.0116,
		Execution: &cexaccount.ExecutionDetail{OrderStatus: "filled", FilledBTC: 0.0116, FilledFiat: 580},
	}
	baseSvc.hedgeResult = &cexaccount.HedgeOpenResult{Venue: "binance_futures", Side: "short", OrderID: "hedge-1", Instrument: "BTCUSDT", Status: "filled", BTCNotional: 0.01}
	baseSvc.livePositions = []*cexaccount.HedgeSnapshot{
		{Venue: "binance_futures", Side: "flat", SizeBTC: 0},
		{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
	}
	wdHash := strings.Repeat("b", 64)
	svc := &fakeBisqCexService{
		hedgelessFakeService: baseSvc,
		queriedHedge:         &cexaccount.HedgeOrderStatus{OrderID: "hedge-1", Instrument: "BTCUSDT", Side: "short", Status: "filled", FilledBTC: 0.01},
		wdStatus: &cexaccount.WithdrawalStatus{
			Provider: "binance", WithdrawalID: "wd-789", Address: plan.FundingAddress,
			AmountBTC: "0.01160000", TxHash: wdHash, CexStatus: "completed",
		},
		wdSent: &cexaccount.WithdrawalStatus{
			Provider: "binance", WithdrawalID: "wd-789", Address: plan.FundingAddress,
		},
	}
	chain := &fakeBisqChainSource{err: bitcoin.ErrFundingUnconfirmed}
	daemon := &fakeBisqDaemon{
		walletSats: 0,
		takeTrade: &bisq.Trade{
			TradeID: "bisq-trade-99", OfferID: "bisq-offer-1", TradeAmountSats: 1_000_000,
			TradeVolume: "550.00 EUR", TradePrice: "55000.00", DepositTxID: strings.Repeat("c", 64),
		},
		counterparty: json.RawMessage(`{"iban":"DE89"}`),
	}
	daemon.foundTrade = daemon.takeTrade

	tf := New(svc, store).WithChainConfirmationSource(chain)
	driver := &ProductionBisqStepDriver{TF: tf, Bisq: daemon, Whitelist: fakeBisqWhitelist{addrs: []string{plan.FundingAddress}}}
	tf.WithBisqStepDriver(driver)

	if err := tf.BisqReady(context.Background(), order); err != nil {
		t.Fatalf("BisqReady: %v", err)
	}

	var actions []db.BisqAction
	runStep := func(wantKind string) {
		t.Helper()
		step, err := tf.NextBisqStep(context.Background(), order, actions)
		if err != nil {
			t.Fatalf("NextBisqStep(%s) err = %v", wantKind, err)
		}
		if step == nil || step.Kind != wantKind {
			t.Fatalf("step = %+v, want %s", step, wantKind)
		}
		key := "bisq-1-" + step.Kind
		receipt, err := step.Perform(context.Background(), key)
		if err != nil {
			t.Fatalf("Perform(%s) err = %v", wantKind, err)
		}
		// Exercise read-only Reconcile on each step too (verifying crash recovery works without double-sending).
		if _, recErr := step.Reconcile(context.Background(), db.BisqAction{Kind: step.Kind, ExternalKey: key, Request: step.Request}); recErr != nil {
			t.Fatalf("Reconcile(%s) err = %v", wantKind, recErr)
		}
		actions = append(actions, db.BisqAction{TransactionID: tx.ID, Kind: step.Kind, ExternalKey: key, Request: step.Request, State: "confirmed", Receipt: receipt})
	}

	runStep(bisqActionPreTradeCheck)
	runStep(bisqActionSpotBuy)
	runStep(bisqActionOpenHedge)
	runStep(bisqActionCexWithdraw)

	// Unconfirmed withdrawal -> ErrBisqWaiting.
	if _, err := tf.NextBisqStep(context.Background(), order, actions); !errors.Is(err, ErrBisqWaiting) {
		t.Fatalf("unconfirmed withdrawal err = %v, want ErrBisqWaiting", err)
	}

	// Failed CEX withdrawal -> fatal error (not waiting forever).
	svc.wdStatus.CexStatus = "failed"
	if _, err := tf.NextBisqStep(context.Background(), order, actions); err == nil || !errors.Is(err, cexaccount.ErrWithdrawalFailed) {
		t.Fatalf("failed withdrawal err = %v, want ErrWithdrawalFailed", err)
	}
	svc.wdStatus.CexStatus = "completed"

	// Confirmed on-chain, but Bisq daemon wallet not yet synced -> ErrBisqWaiting.
	chain.err = nil
	if _, err := tf.NextBisqStep(context.Background(), order, actions); !errors.Is(err, ErrBisqWaiting) {
		t.Fatalf("unsynced bisq wallet err = %v, want ErrBisqWaiting", err)
	}

	// Bisq wallet synced -> yields take step!
	daemon.walletSats = 1_160_000
	runStep(bisqActionTake)

	if daemon.takeCalls != 1 || daemon.lastTakeParams.DeadlineAt.IsZero() {
		t.Fatalf("GuardedTakeOffer calls=%d params=%+v", daemon.takeCalls, daemon.lastTakeParams)
	}
	// Done -> nil, nil triggers FinishBisqRun.
	if step, err := tf.NextBisqStep(context.Background(), order, actions); err != nil || step != nil {
		t.Fatalf("after take: step=%+v err=%v", step, err)
	}
	updated, _ := store.GetTransaction(tx.ID)
	if len(updated.CounterpartyPaymentInfo) == 0 || !db.HasRelayCompleted(updated.CexToDexWithdrawalTxDetails) {
		t.Fatalf("missing counterparty/direct relay persistence: cp=%s relay=%s", updated.CounterpartyPaymentInfo, updated.CexToDexWithdrawalTxDetails)
	}
}

func TestProductionBisqDriverHedgelessRefillIsolationAndPoolRelease(t *testing.T) {
	store := &poolReleaseFakeStore{fakeStore: newFakeStore()}
	plan := sampleBisqPlan()
	plan.MaxFundingFeeSats = 2_500
	order := Order{
		Provider:             "binance",
		MarketSide:           "bid",
		BTCAmount:            0.01,
		FiatCurrency:         "EUR",
		RequiredCapital:      700,
		RequiredBTCLiquidity: 0.0116,
		SecurityDepositBTC:   0.0015,
		OfferID:              "bisq-offer-2",
		Dex:                  "bisq",
		FiatAmount:           550,
		PaymentMethod:        "SEPA",
		TradeMode:            cexaccount.TradeModeHedgelessDoubleCollateral,
		ResolvedRoute: &ResolvedRoute{
			CostInputs: db.RouteCostInputs{ReferencePrice: 50000}, TotalCostBTC: 0.0004, NetPremiumPercent: 6,
			ConfigVersion: 1, SnapshotRevision: 1, ResolvedAt: time.Now().UTC().Format(time.RFC3339),
			TradeMode: cexaccount.TradeModeHedgelessDoubleCollateral, TargetDirection: "bid", MarketSide: "bid",
			Provider: "binance", Settlement: "onchain_hub", NeedsHub: true, FiatCurrency: "EUR", FiatAmount: 550,
			BTCAmount: 0.01, RequiredCapital: 700, RequiredBTCLiquidity: 0.0116, SecurityDepositBTC: 0.0015,
		},
		BisqPlan: plan,
	}
	orderJSON, _ := json.Marshal(order)
	meta, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{BisqExecution: plan, ResolvedRoute: order.ResolvedRoute, TradeflowOrder: orderJSON})
	tx := &db.Transaction{
		Dex: db.DexBisq, TradeMode: order.TradeMode, Status: db.StatusHedgelessTradeStarted,
		BTCPoolRefillStatus: refillPending, BTCRequiredLiquidity: 0.0116, DexOfferCreation: meta,
	}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	order.TransactionID = tx.ID

	baseSvc := hedgelessService()
	baseSvc.balances = []float64{0.05, 0.05}
	svc := &fakeBisqCexService{hedgelessFakeService: baseSvc, refillErr: errors.New("binance temporary 503")}
	wallet := &fakePreparedFundingWallet{leaseDuration: 10 * time.Minute, fakeLabeledWallet: fakeLabeledWallet{foundTxID: strings.Repeat("d", 64), found: true}}
	chain := &fakeBisqChainSource{err: bitcoin.ErrFundingUnconfirmed}
	daemon := &fakeBisqDaemon{
		walletSats: 1_160_000,
		takeTrade:  &bisq.Trade{TradeID: "bisq-hl-1", OfferID: "bisq-offer-2", TradeAmountSats: 1_000_000, TradeVolume: "550.00 EUR", DepositTxID: strings.Repeat("b", 64)},
	}
	daemon.foundTrade = daemon.takeTrade
	tf := New(svc, store).WithHedgelessExecution(&fakeHedgelessDEX{}, wallet).WithChainConfirmationSource(chain)
	driver := &ProductionBisqStepDriver{TF: tf, Bisq: daemon}
	tf.WithBisqStepDriver(driver)

	if err := tf.BisqReady(context.Background(), order); err != nil {
		t.Fatalf("BisqReady hedgeless: %v", err)
	}

	var actions []db.BisqAction
	runStep := func(wantKind string) json.RawMessage {
		t.Helper()
		step, err := tf.NextBisqStep(context.Background(), order, actions)
		if err != nil || step == nil || step.Kind != wantKind {
			t.Fatalf("NextBisqStep(%s) = (%+v, %v)", wantKind, step, err)
		}
		key := "bisq-1-" + step.Kind
		receipt, err := step.Perform(context.Background(), key)
		if err != nil {
			t.Fatalf("Perform(%s) err = %v", wantKind, err)
		}
		actions = append(actions, db.BisqAction{TransactionID: tx.ID, Kind: step.Kind, ExternalKey: key, Request: step.Request, State: "confirmed", Receipt: receipt})
		return receipt
	}

	runStep(bisqActionPreTradeCheck)
	// Verify hedgeless plannedBuy budgets both LND send fee and Bisq deposit-return fee.
	var preRec bisqPreTradeReceipt
	if err := json.Unmarshal(actions[0].Receipt, &preRec); err != nil {
		t.Fatalf("unmarshal pretrade receipt: %v", err)
	}
	wantMinPlanned := (order.RequiredBTCLiquidity - order.SecurityDepositBTC) + dexaccount.SatsToBTC(int64(plan.MaxFundingFeeSats+plan.MiningFeeSats))
	if preRec.PlannedBuyBTC+1e-12 < wantMinPlanned {
		t.Fatalf("plannedBuy %.8f BTC omitted on-chain fee reserves (want >= %.8f)", preRec.PlannedBuyBTC, wantMinPlanned)
	}
	runStep(bisqActionLNDFundBisq)
	if wallet.lastLabel != "bisq-1-lnd_fund_bisq" || wallet.lastAmount != 1_160_000 {
		t.Fatalf("labeled LND send = (%q, %d)", wallet.lastLabel, wallet.lastAmount)
	}

	// Waiting for 1 block confirmation on LND send.
	if _, err := tf.NextBisqStep(context.Background(), order, actions); !errors.Is(err, ErrBisqWaiting) {
		t.Fatalf("unconfirmed LND send err = %v, want ErrBisqWaiting", err)
	}
	chain.err = nil
	runStep(bisqActionTake)

	// A confirmed take from an earlier process cannot authorize spending
	// if the trade failed or was replaced while offline.
	daemon.foundTrade.HasFailed = true
	if step, err := tf.NextBisqStep(t.Context(), order, actions); err == nil || step != nil {
		t.Fatal("failed trade authorized refill after restart")
	}
	daemon.foundTrade.HasFailed = false
	daemon.foundTrade.TradeID = "another"
	if step, err := tf.NextBisqStep(t.Context(), order, actions); err == nil || step != nil {
		t.Fatal("different trade authorized refill after restart")
	}
	daemon.foundTrade.TradeID = "bisq-hl-1"
	chain.confs = -1
	if step, err := tf.NextBisqStep(t.Context(), order, actions); !errors.Is(err, ErrBisqWaiting) || step != nil {
		t.Fatal("unconfirmed deposit authorized refill")
	}
	alerts := &recordingAnomalyAlerter{}
	tf.WithAnomalyNotifier(alerts)
	plan.DeadlineAt = time.Now().Add(-time.Second)
	for _, lookupErr := range []error{nil, errors.New("invalid confirmed height")} {
		chain.err = lookupErr
		if step, err := tf.NextBisqStep(t.Context(), order, actions); !errors.Is(err, ErrBisqWaiting) || step != nil {
			t.Fatalf("post-take deposit wait at deadline = (%v, %v)", step, err)
		}
	}
	if len(alerts.events) != 1 || daemon.takeCalls != 1 {
		t.Fatalf("alerts=%v takes=%d", alerts.events, daemon.takeCalls)
	}
	chain.err = nil
	chain.confs = 1

	// Refill fails on Binance -> MUST NOT error out bisqexec; instead isolate to BTCPoolRefillStatus,
	// where the refill worker looks the unclear order up.
	refillReceipt := runStep(bisqActionRefillPool)
	if !strings.Contains(string(refillReceipt), `"status":"spot_buy_pending"`) {
		t.Fatalf("refill receipt = %s", refillReceipt)
	}
	if step, err := tf.NextBisqStep(context.Background(), order, actions); err != nil || step != nil {
		t.Fatalf("after refill_pool: step=%+v err=%v", step, err)
	}
	got, _ := store.GetTransaction(tx.ID)
	if got.BTCPoolRefillStatus != refillSpotBuyPending || got.CexBitcoinAmount != 0.01 {
		t.Fatalf("hedgeless row after isolated refill error: refill=%q btc=%.8f", got.BTCPoolRefillStatus, got.CexBitcoinAmount)
	}

	// Post-take BisqManaged rows must advance refill via RefillWorker and release the lnd-pool reservation when restored.
	got.Status = db.StatusDexPositionReleased
	got.BTCPoolRefillStatus = refillAwaitingDeposit
	// Model an independently reconciled fill, withdrawal and deposit.
	amount := preRec.PlannedBuyBTC
	spot, err := baseSvc.MarketBuyBTCForRefill(t.Context(), amount, pretrade.Params{})
	if err != nil {
		t.Fatal(err)
	}
	svc.wdStatus = &cexaccount.WithdrawalStatus{Provider: "binance", WithdrawalID: "wd", Address: "bc1qlnd", CexStatus: "completed", TxHash: "refill-tx"}
	got.BTCPoolRefillDetails, _ = json.Marshal(refillDetails{LNDAddress: "bc1qlnd",
		Attempts:              []refillAttempt{{Attempt: 1, RequestedBTC: amount, Spot: spot, Withdrawal: &WithdrawalResult{Provider: "binance", WithdrawalID: "wd", WalletAddress: "bc1qlnd", AmountBTC: amount}}},
		SecurityDepositReturn: &securityDepositReturnDetails{Status: "initiated", Method: "bisq_withdraw_funds", Memo: "hedgeless-deposit-return-1", Destination: "bc1qlnd", TxID: "dep-return-tx"}})
	tf.WithChainConfirmationSource(confirmedChain{})
	_ = store.UpdateTransaction(got)
	if err := tf.advanceRefill(context.Background(), got); err != nil {
		t.Fatalf("advanceRefill post-take BisqManaged: %v", err)
	}
	afterRestore, _ := store.GetTransaction(tx.ID)
	if afterRestore.BTCPoolRefillStatus != refillRestored {
		t.Fatalf("refill status = %q, want restored", afterRestore.BTCPoolRefillStatus)
	}
	if len(store.releasedPoolIDs) != 1 || store.releasedPoolIDs[0] != tx.ID {
		t.Fatalf("releasedPoolIDs = %v, want [%d]", store.releasedPoolIDs, tx.ID)
	}
}

func TestProductionBisqDriverPreparedFundingCaps4HourPlanDeadlineFor10MinLNDLease(t *testing.T) {
	store := newFakeStore()
	plan := sampleBisqPlan()
	plan.MaxFundingFeeSats = 2_500
	plan.DeadlineAt = time.Now().Add(db.DefaultBisqAcceptedDeadline) // 4h deadline
	order := Order{
		Provider:             "binance",
		MarketSide:           "bid",
		BTCAmount:            0.01,
		FiatCurrency:         "EUR",
		RequiredBTCLiquidity: 0.0116,
		SecurityDepositBTC:   0.0015,
		OfferID:              "bisq-offer-lease",
		Dex:                  "bisq",
		FiatAmount:           550,
		PaymentMethod:        "SEPA",
		TradeMode:            cexaccount.TradeModeHedgelessDoubleCollateral,
		BisqPlan:             plan,
	}
	meta, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{BisqExecution: plan})
	tx := &db.Transaction{Dex: db.DexBisq, TradeMode: order.TradeMode, Status: db.StatusHedgelessTradeStarted, DexOfferCreation: meta}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	order.TransactionID = tx.ID

	// Real LND /v2/wallet/psbt/fund defaults to a 10-minute UTXO lease.
	wallet := &fakePreparedFundingWallet{leaseDuration: 10 * time.Minute}
	tf := New(hedgelessService(), store).WithHedgelessExecution(&fakeHedgelessDEX{}, wallet)
	driver := &ProductionBisqStepDriver{TF: tf, Bisq: &fakeBisqDaemon{}}
	step, err := driver.lndFundBisqStep(order, plan)
	if err != nil {
		t.Fatalf("lndFundBisqStep: %v", err)
	}
	if _, err := step.Perform(context.Background(), "bisq-1-lnd_fund_bisq"); err != nil {
		t.Fatalf("Perform with 4h plan deadline and 10m LND lease failed: %v", err)
	}
	if time.Until(wallet.prepareDeadline) > 4*time.Minute {
		t.Fatalf("PrepareFunding deadline too far out (%v); would fail real 10m LND lease", time.Until(wallet.prepareDeadline))
	}
}

func TestBisqFundingNeverFallsBackToEstimatedSend(t *testing.T) {
	plan := sampleBisqPlan()
	store := newFakeStore()
	tx := &db.Transaction{Dex: db.DexBisq, Status: db.StatusHedgelessTradeStarted}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	order := Order{TransactionID: tx.ID, BisqPlan: plan, TradeMode: cexaccount.TradeModeHedgelessDoubleCollateral}
	legacy := &fakeLegacyWallet{}
	tf := New(hedgelessService(), store).WithHedgelessExecution(&fakeHedgelessDEX{}, legacy).WithChainConfirmationSource(&fakeBisqChainSource{})
	driver := &ProductionBisqStepDriver{TF: tf, Bisq: &fakeBisqDaemon{}}
	if err := driver.Ready(context.Background(), order); err == nil {
		t.Fatal("admitted a wallet without prepared funding")
	}
	step, err := driver.lndFundBisqStep(order, plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := step.Perform(context.Background(), "test"); err == nil || legacy.sendCalls != 0 {
		t.Fatal("legacy send was allowed")
	}
	wallet := &fakePreparedFundingWallet{leaseDuration: 10 * time.Minute}
	tf.WithHedgelessExecution(&fakeHedgelessDEX{}, wallet)
	for _, cap := range []uint64{400, 0} {
		plan.MaxFundingFeeSats = cap
		step, err := driver.lndFundBisqStep(order, plan)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := step.Perform(context.Background(), "test"); err == nil || wallet.lastLabel != "" || wallet.sendCalls != 0 {
			t.Fatalf("published with fee cap %d", cap)
		}
	}
	if wallet.prepareDeadline.IsZero() {
		t.Fatal("over-budget test never reached preparation")
	}
}

// Both the fee-capped send and the read-only recovery method must survive
// the production wallet adapter.
var _ preparedFundingSender = dexrelay.LNDAdapter{}

func TestBisqTakeRejectsUnsafeDaemonRepliesAndRecovery(t *testing.T) {
	plan := sampleBisqPlan()
	order := hedgelessOrder("bisq")
	order.BisqPlan = plan
	order.BTCAmount = .01
	store := newFakeStore()
	tx := &db.Transaction{Dex: db.DexBisq, Status: db.StatusHedgelessTradeStarted}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	order.TransactionID = tx.ID
	daemon := &fakeBisqDaemon{}
	svc := hedgelessService()
	driver := &ProductionBisqStepDriver{TF: New(svc, store), Bisq: daemon}
	step, err := driver.bisqTakeStep(order, plan, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*bisq.Trade){
		"failed before broadcast": func(tr *bisq.Trade) { tr.HasFailed = true; tr.DepositTxID = "" },
		"failed after broadcast":  func(tr *bisq.Trade) { tr.HasFailed = true },
		"error":                   func(tr *bisq.Trade) { tr.ErrorMessage = "failed" },
		"dispute":                 func(tr *bisq.Trade) { tr.DisputeState = "MEDIATION_REQUESTED" },
		"closed":                  func(tr *bisq.Trade) { tr.IsCompleted = true },
		"offer":                   func(tr *bisq.Trade) { tr.OfferID = "other" },
		"no amount":               func(tr *bisq.Trade) { tr.TradeAmountSats = 0 },
		"below minimum":           func(tr *bisq.Trade) { tr.TradeVolume = "549.99 EUR" },
		"wrong currency":          func(tr *bisq.Trade) { tr.TradeVolume = "550.00 USD" },
		"no volume":               func(tr *bisq.Trade) { tr.TradeVolume = "" },
		"no deposit":              func(tr *bisq.Trade) { tr.DepositTxID = "" },
		"bad deposit":             func(tr *bisq.Trade) { tr.DepositTxID = "invalid" },
	} {
		t.Run(name, func(t *testing.T) {
			tr := &bisq.Trade{TradeID: "trade", OfferID: order.OfferID, TradeAmountSats: plan.TradeAmountSats, TradeVolume: plan.Volume, DepositTxID: strings.Repeat("a", 64)}
			mutate(tr)
			daemon.takeTrade, daemon.foundTrade = tr, tr
			if receipt, err := step.Perform(t.Context(), "take"); err == nil || receipt != nil {
				t.Fatalf("unsafe take receipt %s", receipt)
			}
			if receipt, err := step.Reconcile(t.Context(), db.BisqAction{State: "intent"}); err == nil || receipt != nil {
				t.Fatalf("unsafe recovered receipt %s", receipt)
			}
			if store.only(t).CexBitcoinAmount != 0 || svc.refillCalls != 0 || svc.withdrawCallCount != 0 {
				t.Fatal("failed trade advanced")
			}
		})
	}
}

// Shadow the prepared-funding method to exercise an old rate-only wallet.
type fakeLegacyWallet struct {
	fakeLabeledWallet
	PrepareFunding struct{}
}

func TestHedgelessBisqCountsFundingCapOnce(t *testing.T) {
	order := Order{
		Dex: "bisq", TradeMode: "hedgeless_double_collateral", BTCAmount: .01,
		RequiredBTCLiquidity: .0116, SecurityDepositBTC: .0015,
		ResolvedRoute: &db.ResolvedRoute{Settlement: "onchain_hub", NeedsHub: true,
			CostInputs: db.RouteCostInputs{MinerFeeBTC: .00017}},
		BisqPlan: &db.BisqExecutionPlan{TotalToPaySats: 1160000, SecurityDepositSats: 150000, MiningFeeSats: 2000, MaxFundingFeeSats: 7500},
	}
	exposure, err := tradeExposure(order)
	if err != nil || !sameBTC(exposure, .011675) {
		t.Fatalf("wallet debit including funding cap = %.8f, err %v", exposure, err)
	}
	gross, err := new(TradeFlow).normalizedSpot(t.Context(), order, nil)
	// Replace the debit minus the deposit, plus the deposit return fee.
	if err != nil || !sameBTC(gross, .01025) {
		t.Fatalf("replacement buy = %.8f, err %v", gross, err)
	}
}
