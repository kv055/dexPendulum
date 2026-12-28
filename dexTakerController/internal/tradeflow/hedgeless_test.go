package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

type hedgelessFakeService struct {
	*fakeService
	balances       []float64
	refillCalls    int
	refillAmounts  []float64
	refillFees     []cexaccount.FeeLine
	withdrawStatus *cexaccount.WithdrawalStatus
}

func (s *hedgelessFakeService) GetWithdrawalStatus(context.Context, string, string, string) (*cexaccount.WithdrawalStatus, error) {
	return s.withdrawStatus, nil
}

type confirmedChain struct{}

func (confirmedChain) ProveFunding(_ context.Context, id, addr string, sats uint64, _ int64) (*bitcoin.FundingProof, error) {
	return &bitcoin.FundingProof{TxID: id, Address: addr, AmountSats: sats, Confirmations: 6}, nil
}

func (confirmedChain) TransactionConfirmations(context.Context, string) (int, error) { return 6, nil }

func (s *hedgelessFakeService) LNDPoolBalanceBTC(context.Context, string) (float64, error) {
	if len(s.balances) == 0 {
		return 0, nil
	}
	v := s.balances[0]
	if len(s.balances) > 1 {
		s.balances = s.balances[1:]
	}
	return v, nil
}

func (s *hedgelessFakeService) MarketBuyBTCForRefill(_ context.Context, amount float64, _ pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	s.refillCalls++
	s.refillAmounts = append(s.refillAmounts, amount)
	return &cexaccount.SpotOrderResult{Provider: "binance", OrderID: "refill-1", Status: "filled", Execution: &cexaccount.ExecutionDetail{FilledBTC: amount, FilledFiat: amount * 50000, Fees: s.refillFees}}, nil
}

type fakeHedgelessDEX struct {
	takeCalls int
	lastInput dexaccount.OfferInput
	result    *dexaccount.TakeResult
}

func (d *fakeHedgelessDEX) Take(_ context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error) {
	d.takeCalls++
	d.lastInput = in
	if in.Exchange == "hodlhodl" && d.result != nil && d.result.Execution != nil && d.result.Execution["volume_sat"] == nil {
		d.result.Execution["volume_sat"] = dexaccount.BTCToSats(in.BTCAmount)
	}
	return d.result, nil
}
func (d *fakeHedgelessDEX) CheckRoboSats(context.Context, dexaccount.OfferInput) error { return nil }
func (d *fakeHedgelessDEX) ResolveDeposit(context.Context, string, map[string]any) (string, string, error) {
	return "", "", nil
}

type fakeHedgelessWallet struct {
	sendCalls, payCalls int
	lastSendSat         int64
	lastAddress         string
}

func (w *fakeHedgelessWallet) SendOnChain(_ context.Context, toAddress string, amountSat, _ int64) (string, error) {
	w.sendCalls++
	w.lastSendSat = amountSat
	w.lastAddress = toAddress
	return "dex-funding-tx", nil
}
func (w *fakeHedgelessWallet) PayInvoice(context.Context, string, int64) (string, error) {
	w.payCalls++
	return "payment-hash", nil
}
func (w *fakeHedgelessWallet) DecodeInvoice(context.Context, string) (*lnd.DecodedInvoice, error) {
	return &lnd.DecodedInvoice{Destination: "03destination", PaymentHash: "hash", NumSatoshis: "2000000", Timestamp: strconv.FormatInt(time.Now().Unix(), 10), Expiry: "86400"}, nil
}

type fakeLiquidityExecutor struct {
	err          error
	ensureCalls  int
	releaseCalls int
}

func (f *fakeLiquidityExecutor) EnsureOutbound(context.Context, string, uint, *pretrade.Report) error {
	f.ensureCalls++
	return f.err
}

func (f *fakeLiquidityExecutor) Release(context.Context, string) error {
	f.releaseCalls++
	return nil
}

type fakeBisqResolver struct{ balanceCalls int }

func (r *fakeBisqResolver) DirectDestination(context.Context, string) (string, error) {
	return "bc1qbisq", nil
}
func (r *fakeBisqResolver) DirectBalanceBTC(context.Context, string, string) (float64, error) {
	r.balanceCalls++
	if r.balanceCalls == 1 {
		return 0, nil
	}
	return 0.02, nil
}

func hedgelessOrder(dex string) Order {
	order := Order{Provider: "binance", MarketSide: "bid", BTCAmount: 0.018, RequiredBTCLiquidity: 0.02,
		SecurityDepositBTC: 0.002, FiatCurrency: "EUR", RequiredCapital: 1000, OfferID: "offer-1",
		Dex: dex, FiatAmount: 900, PaymentMethod: "SEPA", TradeMode: cexaccount.TradeModeHedgelessDoubleCollateral}
	if dex == "bisq" {
		order.BisqPlan = &db.BisqExecutionPlan{TradeAmountSats: 1800000, TotalToPaySats: 2000000, SecurityDepositSats: 200000, MaxFundingFeeSats: 300, MaxCexFiatSpend: 1200}
		order.ResolvedRoute = &ResolvedRoute{ConfigVersion: 1, Provider: "binance", Settlement: "onchain_direct", BTCAmount: .018, RequiredCapital: 910, FiatAmount: 1000, NetPremiumPercent: 6, CostInputs: db.RouteCostInputs{ReferencePrice: 50000}}
	}
	if dex == "hodlhodl" || dex == "peachbitcoin" {
		order.ResolvedRoute = &db.ResolvedRoute{ConfigVersion: 1, Provider: order.Provider, RequiredCapital: order.RequiredCapital, BTCAmount: order.BTCAmount, Settlement: "onchain_hub", CostInputs: db.RouteCostInputs{MinerFeeBTC: .000006}}
	}
	if dex == "robosats" {
		order.SelectedOffer, _ = json.Marshal(map[string]any{
			"offer_id": "offer-1", "exchange": "robosats", "venue_coordinator_id": "expats",
		})
	}
	return order
}

func hedgelessService() *hedgelessFakeService {
	base := happyFake()
	base.withdrawResult.WalletAddress = "bc1qlnd"
	base.preTradeReport = &pretrade.Report{OK: true, LNDWithdrawAddress: "bc1qlnd"}
	return &hedgelessFakeService{fakeService: base, balances: []float64{0.10, 0.08}}
}

func TestRunHedgelessHodlHodlFundsBeforeRefillAndSkipsHedge(t *testing.T) {
	svc := hedgelessService()
	svc.balances = []float64{0.10, 0.082}
	store := newFakeStore()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl"}, DepositAddress: "bc1qescrow"}}
	wallet := &fakeHedgelessWallet{}
	tf := New(svc, store).WithHedgelessExecution(dex, wallet)

	order := hedgelessOrder("hodlhodl")
	order.SecurityDepositBTC = 0
	order.RequiredBTCLiquidity = order.BTCAmount
	result, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Hedge != nil || result.DEXFunding == nil || result.PoolRefill == nil {
		t.Fatalf("result = %+v", result)
	}
	if wallet.sendCalls != 1 || wallet.payCalls != 0 || dex.takeCalls != 1 {
		t.Fatalf("calls send/pay/take = %d/%d/%d", wallet.sendCalls, wallet.payCalls, dex.takeCalls)
	}
	if svc.hedgeCallCount != 0 || svc.refillCalls != 1 || svc.withdrawCallCount != 1 {
		t.Fatalf("hedge/refill/withdraw = %d/%d/%d", svc.hedgeCallCount, svc.refillCalls, svc.withdrawCallCount)
	}
	row := store.only(t)
	if row.Status != "DexPositionTaken" || row.BTCPoolRefillStatus != refillWithdrawalInitiated || row.BTCPoolTargetBTC != 0.10 {
		t.Fatalf("row = %+v", row)
	}
	svc.balances = []float64{.1}
	if err := tf.advanceRefill(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if store.only(t).BTCPoolRefillStatus != refillWithdrawalInitiated {
		t.Fatal("unrelated pool funds bypassed pending withdrawal")
	}

}

func TestRunHedgelessCoinbaseRefillGrossesUpAndWithdrawsNet(t *testing.T) {
	svc := hedgelessService()
	svc.balances = []float64{0.10, 0.082}
	order := hedgelessOrder("hodlhodl")
	order.Provider = "coinbase"
	order.CEXWithdrawalFeeBTC = 0.0001
	order.SecurityDepositBTC = 0
	order.RequiredBTCLiquidity = order.BTCAmount
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl"}, DepositAddress: "bc1qescrow"}}
	_, err := New(svc, newFakeStore()).WithHedgelessExecution(dex, &fakeHedgelessWallet{}).Run(context.Background(), order)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(svc.refillAmounts) != 1 || math.Abs(svc.refillAmounts[0]-0.018103) > 1e-12 {
		t.Fatalf("refill amounts = %v, want gross 0.01810300", svc.refillAmounts)
	}
	if math.Abs(svc.lastWithdrawAmount-0.018003) > 1e-12 {
		t.Fatalf("withdraw amount = %.8f, want net 0.01800300", svc.lastWithdrawAmount)
	}
}

func TestRunHedgelessRoboSatsPaysInvoice(t *testing.T) {
	svc := hedgelessService()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"position_id": "p-1", "exchange": "robosats"}, LNInvoice: "lnbc1invoice"}}
	wallet := &fakeHedgelessWallet{}
	_, err := New(svc, newFakeStore()).WithHedgelessExecution(dex, wallet).Run(context.Background(), hedgelessOrder("robosats"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if wallet.payCalls != 1 || wallet.sendCalls != 0 {
		t.Fatalf("pay/send = %d/%d", wallet.payCalls, wallet.sendCalls)
	}
	if got := svc.refillAmounts[0]; math.Abs(got-0.018) > 1e-12 {
		t.Fatalf("initial refill = %.8f BTC, want traded amount 0.01800000 without the 0.002 bond", got)
	}
}

func TestRunHedgelessRoboSatsFundedSkipsInvoicePayment(t *testing.T) {
	svc := hedgelessService()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{
		"position_id": "p-1", "exchange": "robosats", "robosats_funded": true, "payment_hash": "escrow-hash", "amount_sat": int64(1_800_000),
	}, LNInvoice: "lnbc1shouldnotpay"}}
	wallet := &fakeHedgelessWallet{}
	_, err := New(svc, newFakeStore()).WithHedgelessExecution(dex, wallet).Run(context.Background(), hedgelessOrder("robosats"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if wallet.payCalls != 0 {
		t.Fatalf("paid invoice after coordinator-confirmed escrow: %d", wallet.payCalls)
	}
}

func TestRunHedgelessBisqFundsIntegratedWalletBeforeTake(t *testing.T) {
	svc := hedgelessService()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"trade_id": "t-1", "exchange": "bisq"}}}
	wallet := &fakeHedgelessWallet{}
	resolver := &fakeBisqResolver{}
	_, err := New(svc, newFakeStore()).WithDirectDestinationResolver(resolver).WithHedgelessExecution(dex, wallet).Run(context.Background(), hedgelessOrder("bisq"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if wallet.sendCalls != 1 || dex.takeCalls != 1 || resolver.balanceCalls < 2 {
		t.Fatalf("send/take/balance = %d/%d/%d", wallet.sendCalls, dex.takeCalls, resolver.balanceCalls)
	}
}

func TestBisqWalletFundingAloneCannotStartRefill(t *testing.T) {
	svc := hedgelessService()
	store := newFakeStore()
	wallet := &fakeHedgelessWallet{}
	tf := New(svc, store).WithDirectDestinationResolver(&fakeBisqResolver{}).WithHedgelessExecution(&fakeHedgelessDEX{}, wallet)
	if _, err := tf.Run(t.Context(), hedgelessOrder("bisq")); err == nil {
		t.Fatal("accepted a missing take receipt")
	}
	row := store.only(t)
	if wallet.sendCalls != 1 || !db.HasRelayCompleted(row.CexToDexWithdrawalTxDetails) || svc.refillCalls != 0 || row.BTCPoolRefillStatus != refillNeedsReview {
		t.Fatal("wallet funding should be recorded and parked without buying")
	}
	// Older rows may already be marked taken when the worker restarts.
	row.Status = db.StatusDexPositionTaken
	row.BTCPoolRefillStatus = refillPending
	if err := tf.advanceRefill(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if svc.refillCalls != 0 || store.only(t).BTCPoolRefillStatus != refillNeedsReview {
		t.Fatal("background recovery bypassed Bisq verification")
	}
}

func TestRunHedgelessBisqPlanFundsDepositAndFees(t *testing.T) {
	svc := hedgelessService()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"trade_id": "t-1", "exchange": "bisq", "fiat_amount": 550.0}}}
	wallet := &fakeHedgelessWallet{}
	resolver := &fakeBisqResolver{}
	order := hedgelessOrder("bisq")
	order.ResolvedRoute = &ResolvedRoute{ConfigVersion: 1, Provider: "binance", Settlement: "onchain_direct", BTCAmount: .01, RequiredCapital: 510, FiatAmount: 550, NetPremiumPercent: 6, CostInputs: db.RouteCostInputs{ReferencePrice: 50000}}
	order.BisqPlan = &db.BisqExecutionPlan{MaxCexFiatSpend: 1200,
		TradeAmountSats:     1_000_000,
		SecurityDepositSats: 150_000,
		TakerFeeSats:        8_000,
		MiningFeeSats:       2_000,
		TotalToPaySats:      1_160_000,
		MaxFundingFeeSats:   300,
		PaymentAccountID:    "acct-9",
		FundingAddress:      "bc1qdesignated",
		MaxWalletDebitSats:  1_160_000,
		FiatAmount:          550,
		MinVolumeAsLong:     5_500_000,
	}
	order.BTCAmount = 0.01
	order.RequiredBTCLiquidity = 0.02
	_, err := New(svc, newFakeStore()).WithDirectDestinationResolver(resolver).WithHedgelessExecution(dex, wallet).Run(context.Background(), order)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if wallet.lastSendSat != 1_160_000 {
		t.Fatalf("funded %d sats, want 1160000 (principal+deposit+fees)", wallet.lastSendSat)
	}
	if wallet.lastAddress != "bc1qdesignated" {
		t.Fatalf("funding address = %q", wallet.lastAddress)
	}
	if dex.lastInput.PaymentAccountID != "acct-9" || dex.lastInput.BTCAmount != 0.01 {
		t.Fatalf("take input = %+v", dex.lastInput)
	}
}

func TestRunHedgelessSafeLiquidityPreparationFailureIsTerminal(t *testing.T) {
	svc := hedgelessService()
	svc.preTradeReport.SwapRequired = true
	svc.preTradeReport.SwapShortfallSat = 50_000
	store := newFakeStore()
	liquidity := &fakeLiquidityExecutor{err: preparationError("balance_check", false, errors.New("wallet unavailable"))}
	tf := New(svc, store).
		WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).
		WithLiquidityExecutor(liquidity)

	if _, err := tf.Run(context.Background(), hedgelessOrder("robosats")); err == nil {
		t.Fatal("expected liquidity preparation failure")
	}
	row := store.only(t)
	if row.Status != db.StatusHedgelessPreparationFailed || !row.TransactionComplete {
		t.Fatalf("terminal preparation row = %+v", row)
	}
	if row.BTCPoolRefillStatus != refillRestored {
		t.Fatalf("refill status = %q, want %q", row.BTCPoolRefillStatus, refillRestored)
	}
	if row.StatusReason == nil || !strings.Contains(*row.StatusReason, "wallet unavailable") {
		t.Fatalf("status reason = %v", row.StatusReason)
	}
	if liquidity.releaseCalls != 1 {
		t.Fatalf("release calls = %d, want 1", liquidity.releaseCalls)
	}
}

func TestRunHedgelessRiskyLiquidityPreparationFailureNeedsReview(t *testing.T) {
	svc := hedgelessService()
	svc.preTradeReport.SwapRequired = true
	svc.preTradeReport.SwapShortfallSat = 50_000
	store := newFakeStore()
	liquidity := &fakeLiquidityExecutor{err: preparationError("settlement", true, errors.New("swap settlement unknown"))}
	tf := New(svc, store).
		WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).
		WithLiquidityExecutor(liquidity)

	if _, err := tf.Run(context.Background(), hedgelessOrder("robosats")); err == nil {
		t.Fatal("expected ambiguous liquidity preparation failure")
	}
	row := store.only(t)
	if row.Status != db.StatusLiquidityPreparationNeedsReview || row.TransactionComplete {
		t.Fatalf("review preparation row = %+v", row)
	}
	if row.BTCPoolRefillStatus != refillNeedsReview {
		t.Fatalf("refill status = %q, want %q", row.BTCPoolRefillStatus, refillNeedsReview)
	}
	if row.StatusReason == nil || !strings.Contains(*row.StatusReason, "swap settlement unknown") {
		t.Fatalf("status reason = %v", row.StatusReason)
	}
	if liquidity.releaseCalls != 0 {
		t.Fatalf("ambiguous reservation was released %d times", liquidity.releaseCalls)
	}
}

func TestRunHedgelessRejectsSecondActiveCycle(t *testing.T) {
	store := newFakeStore()
	store.rows[7] = &db.Transaction{ID: 7, TradeMode: cexaccount.TradeModeHedgelessDoubleCollateral, BTCPoolRefillStatus: refillNeedsReview}
	_, err := New(hedgelessService(), store).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).Run(context.Background(), hedgelessOrder("hodlhodl"))
	if err == nil {
		t.Fatal("expected active-cycle rejection")
	}
}

func TestAdvanceRefillDoesNotReleaseAmbiguousFundingReservation(t *testing.T) {
	store := newFakeStore()
	store.rows[9] = &db.Transaction{
		ID: 9, TradeMode: cexaccount.TradeModeHedgelessDoubleCollateral,
		Status: db.StatusHedgelessTradeStarted, BTCPoolRefillStatus: refillPending,
		BTCPoolTargetBTC: 0.1, UpdatedAt: time.Now().Add(-10 * time.Minute),
	}
	svc := hedgelessService()
	svc.balances = []float64{0.1}
	tf := New(svc, store)
	if err := tf.advanceRefill(context.Background(), store.rows[9]); err != nil {
		t.Fatalf("advanceRefill: %v", err)
	}
	row := store.rows[9]
	if row.Status != db.StatusLiquidityPreparationNeedsReview || row.BTCPoolRefillStatus != refillNeedsReview {
		t.Fatalf("ambiguous row was not parked: %+v", row)
	}
}

func TestAdvanceRefillParksConfirmedShortfallWithoutAnotherBuy(t *testing.T) {
	svc := hedgelessService()
	store := newFakeStore()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"trade_id": "trade-1", "exchange": "bisq"}}}
	tf := New(svc, store).WithDirectDestinationResolver(&fakeBisqResolver{}).WithHedgelessExecution(dex, &fakeHedgelessWallet{}).WithChainConfirmationSource(confirmedChain{})
	result, err := tf.Run(context.Background(), hedgelessOrder("bisq"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	row := store.rows[result.TransactionID]
	svc.withdrawStatus = &cexaccount.WithdrawalStatus{Provider: "binance", WithdrawalID: "wd-789", CexStatus: "completed", TxHash: "refill-tx"}
	svc.balances = []float64{0.098, 0.098}
	if err := tf.advanceRefill(context.Background(), row); err != nil {
		t.Fatalf("advance initial refill: %v", err)
	}
	if row = store.rows[result.TransactionID]; row.BTCPoolRefillStatus != refillAwaitingDeposit {
		t.Fatalf("pool status = %q, want %q", row.BTCPoolRefillStatus, refillAwaitingDeposit)
	}
	if svc.refillCalls != 1 {
		t.Fatalf("refill calls before deposit return = %d, want 1", svc.refillCalls)
	}

	details := decodeRefillDetails(row.BTCPoolRefillDetails)
	row.Status = db.StatusDexPositionReleased
	details.SecurityDepositReturn = &securityDepositReturnDetails{Status: "initiated", Method: "bisq_withdraw_funds", Destination: "bc1qlnd", Memo: "hedgeless-deposit-return-1", TxID: "deposit-return-tx"}
	row.BTCPoolRefillDetails, _ = json.Marshal(details)
	store.rows[row.ID] = row
	svc.balances = []float64{0.0999}
	if err := tf.advanceRefill(context.Background(), row); err != nil {
		t.Fatalf("advance returned deposit: %v", err)
	}
	if svc.refillCalls != 1 || store.rows[result.TransactionID].BTCPoolRefillStatus != refillNeedsReview {
		t.Fatalf("shortfall authorized another purchase or skipped review: %v", svc.refillAmounts)
	}
}

func TestReconcilePoolRefillRequiresRestoredBalance(t *testing.T) {
	svc := hedgelessService()
	store := newFakeStore()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl"}, DepositAddress: "bc1qescrow"}}
	tf := New(svc, store).WithHedgelessExecution(dex, &fakeHedgelessWallet{}).WithChainConfirmationSource(confirmedChain{})
	order := hedgelessOrder("hodlhodl")
	order.SecurityDepositBTC = 0
	order.RequiredBTCLiquidity = order.BTCAmount
	result, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	row := store.rows[result.TransactionID]
	row.BTCPoolRefillStatus = refillNeedsReview
	svc.withdrawStatus = &cexaccount.WithdrawalStatus{Provider: "binance", WithdrawalID: "wd-789", CexStatus: "completed", TxHash: "refill-tx"}
	svc.balances = []float64{0.09}
	if _, err := tf.ReconcilePoolRefill(context.Background(), row.ID); err == nil {
		t.Fatal("expected below-target rejection")
	}
	svc.balances = []float64{0.10}
	reconciled, err := tf.ReconcilePoolRefill(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("ReconcilePoolRefill: %v", err)
	}
	if reconciled.BTCPoolRefillStatus != refillRestored {
		t.Fatalf("status = %q", reconciled.BTCPoolRefillStatus)
	}
}

type unconfirmedRefillService struct{ *hedgelessFakeService }

func (s *unconfirmedRefillService) MarketBuyBTCForRefill(context.Context, float64, pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	return &cexaccount.SpotOrderResult{OrderID: "pending", Status: "submitted", Execution: &cexaccount.ExecutionDetail{OrderStatus: "unknown", PollIncomplete: true}}, nil
}

func TestRefillNeverWithdrawsRequestedAmountForUnknownFill(t *testing.T) {
	svc := &unconfirmedRefillService{hedgelessService()}
	store := newFakeStore()
	tf := New(svc, store)
	order := hedgelessOrder("hodlhodl")
	id, err := createHedgelessRow(store, order, 0.2, "bc1qtest")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tf.startRefill(context.Background(), id, order, pretrade.Params{}, "bc1qtest", 0.01, 1); err == nil {
		t.Fatal("unconfirmed refill accepted")
	}
	row := store.only(t)
	if row.BTCPoolRefillStatus != refillNeedsReview || !strings.Contains(string(row.BTCPoolRefillDetails), "pending") {
		t.Fatal("missing review state or receipt")
	}
	row.Status = db.StatusDexPositionTaken
	row.BTCPoolRefillStatus = refillSpotBought
	row.UpdatedAt = time.Now().Add(-2 * refillRecoveryGrace)
	if err := tf.advanceRefill(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if svc.withdrawCallCount != 0 || store.only(t).BTCPoolRefillStatus != refillNeedsReview {
		t.Fatal("unknown refill allowed withdrawal")
	}
}

func TestManualRefillCannotSubstituteUnrelatedBalanceForReceipts(t *testing.T) {
	svc := hedgelessService()
	svc.balances = []float64{.1}
	store := &poolReleaseFakeStore{fakeStore: newFakeStore()}
	tf := New(svc, store).WithChainConfirmationSource(confirmedChain{})
	order := hedgelessOrder("bisq")
	id, err := createHedgelessRow(store, order, .1, "bc1qlnd")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tf.startRefill(t.Context(), id, order, pretrade.Params{}, "bc1qlnd", order.BTCAmount, 1); err != nil {
		t.Fatal(err)
	}
	row := store.rows[id]
	row.Status = db.StatusDexPositionReleased
	row.BTCPoolRefillStatus = refillNeedsReview
	details := decodeRefillDetails(row.BTCPoolRefillDetails)
	attempt := details.Attempts[0]
	svc.withdrawStatus = &cexaccount.WithdrawalStatus{Provider: "binance", WithdrawalID: "wd-789", CexStatus: "completed", TxHash: "refill-tx"}
	reject := func(reason string) {
		t.Helper()
		row.BTCPoolRefillDetails, _ = json.Marshal(details)
		before := string(row.BTCPoolRefillDetails)
		if _, err := tf.ReconcilePoolRefill(t.Context(), id); err == nil {
			t.Fatalf("%s: allowed unrelated top-up", reason)
		}
		got := store.rows[id]
		if got.BTCPoolRefillStatus != refillNeedsReview || len(store.releasedPoolIDs) != 0 || string(got.BTCPoolRefillDetails) != before {
			t.Fatalf("%s: changed reservation or audit evidence", reason)
		}
	}
	details.SecurityDepositReturn = &securityDepositReturnDetails{Status: refillNeedsReview, LastError: "unknown"}
	details.Attempts = []refillAttempt{{Attempt: 1, RequestedBTC: order.BTCAmount}}
	reject("unresolved purchase")
	details.Attempts[0] = attempt
	reject("unresolved collateral")
	details.SecurityDepositReturn = nil
	reject("missing return")
	ret := &securityDepositReturnDetails{Method: "bisq_withdraw_funds", Status: "initiated", Destination: "bc1qlnd", TxID: "return-tx", Memo: "hedgeless-deposit-return-1"}
	details.SecurityDepositReturn = ret
	svc.withdrawStatus.CexStatus = "pending"
	reject("unconfirmed withdrawal")
	svc.withdrawStatus.CexStatus = "completed"
	ret.TxID = "refill-tx"
	reject("reused withdrawal proof")
	ret.TxID = "return-tx"
	ret.Destination = "another-address"
	reject("wrong return destination")
	ret.Destination = "bc1qlnd"
	ret.Method = "not_required"
	reject("wrong return method")
	ret.Method = "bisq_withdraw_funds"
	row.BTCPoolRefillDetails, _ = json.Marshal(details)
	restored, err := tf.ReconcilePoolRefill(t.Context(), id)
	if err != nil || restored.BTCPoolRefillStatus != refillRestored || len(store.releasedPoolIDs) != 1 || svc.refillCalls != 1 || svc.withdrawCallCount != 1 {
		t.Fatalf("verified refill: %v, releases=%v, buys=%d, withdrawals=%d", err, store.releasedPoolIDs, svc.refillCalls, svc.withdrawCallCount)
	}
}
func TestAuditOnchainRefill(t *testing.T) {
	svc := hedgelessService()
	svc.balances = []float64{.1, .081997, .1}
	svc.withdrawStatus = &cexaccount.WithdrawalStatus{Provider: "binance", WithdrawalID: "wd-789", CexStatus: "completed", TxHash: "refill", Address: "bc1qlnd"}
	store := newFakeStore()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl"}, DepositAddress: "bc1qescrow"}}
	tf := New(svc, store).WithHedgelessExecution(dex, &fakeHedgelessWallet{}).WithChainConfirmationSource(confirmedChain{})
	o := hedgelessOrder("hodlhodl")
	o.SecurityDepositBTC = 0
	o.RequiredBTCLiquidity = o.BTCAmount
	if _, err := tf.Run(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if err := tf.advanceRefill(t.Context(), store.only(t)); err != nil {
		t.Fatal(err)
	}
	if row := store.only(t); row.BTCPoolRefillStatus != refillRestored || len(svc.refillAmounts) != 1 || !sameBTC(svc.refillAmounts[0], .018003) {
		t.Fatalf("sent .018 plus 300 sats fee, replacement=%v status=%s", svc.refillAmounts, row.BTCPoolRefillStatus)
	}
}
func TestAuditContractVolume(t *testing.T) {
	o := hedgelessOrder("hodlhodl")
	o.SecurityDepositBTC = 0
	o.RequiredBTCLiquidity = o.BTCAmount
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl", "volume_sat": int64(1790000)}, DepositAddress: "bc1qescrow"}}
	w := &fakeHedgelessWallet{}
	_, err := New(hedgelessService(), newFakeStore()).WithHedgelessExecution(dex, w).Run(t.Context(), o)
	if err != nil || w.lastSendSat != 1790000 {
		t.Fatalf("contract=1790000 sent=%d error=%v", w.lastSendSat, err)
	}
}

func (w *fakeHedgelessWallet) PrepareFunding(_ context.Context, a string, sats, _, _ uint64, _ time.Time) (*lnd.PreparedFunding, error) {
	return &lnd.PreparedFunding{Address: a, TxID: "dex-funding-tx", AmountSats: sats, FeeSats: 300}, nil
}
func (w *fakeHedgelessWallet) PublishPreparedFundingWithLabel(ctx context.Context, p lnd.PreparedFunding, label string, _ time.Time) error {
	_, err := w.SendOnChain(ctx, p.Address, int64(p.AmountSats), 2)
	return err
}
func (*fakeHedgelessWallet) ReleasePreparedFunding(context.Context, lnd.PreparedFunding) {}

func TestHodlFundingRejectsUnverifiedExcess(t *testing.T) {
	for _, tc := range []struct {
		name    string
		volume  int64
		deposit float64
	}{
		{"above cap", 1800001, 0},
		{"unconfirmed collateral", 1800000, .002},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := hedgelessOrder("hodlhodl")
			o.SecurityDepositBTC = tc.deposit
			o.RequiredBTCLiquidity = o.BTCAmount + tc.deposit
			dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl", "volume_sat": tc.volume}, DepositAddress: "bc1qescrow"}}
			wallet := &fakeHedgelessWallet{}
			svc := hedgelessService()
			_, err := New(svc, newFakeStore()).WithHedgelessExecution(dex, wallet).Run(t.Context(), o)
			if err == nil || wallet.sendCalls != 0 || svc.refillCalls != 0 {
				t.Fatalf("unapproved funding or refill: %v", err)
			}
		})
	}
}
