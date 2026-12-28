package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

type blockedBinanceService struct {
	*hedgelessFakeService
	gross, commission, fee float64
}

func (s *blockedBinanceService) CheckBinanceWithdrawal(_ context.Context, gross, commission, fee float64) error {
	s.gross, s.commission, s.fee = gross, commission, fee
	return errors.New("BTC withdrawals suspended")
}

func TestBinanceWithdrawalFailureStopsBeforeCommitment(t *testing.T) {
	for _, mode := range []string{"hedgefull_single_collateral", "hedgeless_double_collateral"} {
		t.Run(mode, func(t *testing.T) {
			order := persistOrder()
			order.TradeMode, order.ResolvedRoute.TradeMode = mode, mode
			order.RequiredBTCLiquidity = order.BTCAmount
			order.CEXWithdrawalFeeBTC = 0.00002
			order.ResolvedRoute.CostInputs.SpotTakerFeeBTC = 0.00001
			svc := &blockedBinanceService{hedgelessFakeService: hedgelessService()}
			store, dex, wallet := newFakeStore(), &fakeHedgelessDEX{}, &fakeHedgelessWallet{}
			tf := New(svc, store).WithHedgelessExecution(dex, wallet)
			if _, err := tf.Run(context.Background(), order); err == nil || !strings.Contains(err.Error(), "withdrawals suspended") {
				t.Fatalf("withdrawal check failed to stop execution: %v", err)
			}
			if svc.gross <= order.BTCAmount+order.CEXWithdrawalFeeBTC || svc.commission <= 0 || svc.fee != order.CEXWithdrawalFeeBTC {
				t.Fatalf("wrong withdrawal budget: gross=%v commission=%v fee=%v", svc.gross, svc.commission, svc.fee)
			}
			if svc.spotCallCount+svc.hedgeCallCount+svc.withdrawCallCount+svc.refillCalls+dex.takeCalls+wallet.sendCalls+wallet.payCalls+len(store.rows) != 0 {
				t.Fatal("blocked withdrawal led to a financial commitment")
			}
		})
	}
}

// fakeService is a controllable Service for unit tests.
type fakeService struct {
	preTradeReport *pretrade.Report
	preTradeErr    error
	spotResult     *cexaccount.SpotOrderResult
	spotErr        error
	hedgeResult    *cexaccount.HedgeOpenResult
	hedgeErr       error
	// hedgeFailFirstN fails the first N OpenHedge attempts, then succeeds.
	hedgeFailFirstN int
	withdrawResult  *lnd.WithdrawFromExchangeResult
	withdrawErr     error
	// livePositions is returned by successive LiveHedgePosition calls (the last
	// element repeats once exhausted); nil yields a flat snapshot.
	livePositions []*cexaccount.HedgeSnapshot
	liveErr       error
	// Hedge order-query fixtures, routed by whether the caller passes an
	// exchange order id (receipt confirmation) or only a client id (error-path
	// reconciliation / recovery). An unset by-client query defaults to
	// ErrHedgeOrderNotFound (proven non-placement); an unset by-order query
	// defaults to a filled 0.01 BTC order.
	queryByOrderResult  *cexaccount.HedgeOrderStatus
	queryByOrderErr     error
	queryByClientResult *cexaccount.HedgeOrderStatus
	queryByClientErr    error
	// withdrawAlreadySent is returned by WithdrawalAlreadySent (nil = safe to send).
	withdrawAlreadySent    *cexaccount.WithdrawalStatus
	withdrawAlreadySentErr error

	preTradeCallCount       int
	spotCallCount           int
	lastSpotAmount          float64
	hedgeCallCount          int
	hedgeClientIDs          []string
	queryCallCount          int
	withdrawCallCount       int
	liveCallCount           int
	alreadySentCallCount    int
	lastWithdrawClientReqID string
	lastWithdrawAmount      float64
}

func (f *fakeService) PreTradeCheck(_ context.Context, _ pretrade.Params) (*pretrade.Report, error) {
	f.preTradeCallCount++
	return f.preTradeReport, f.preTradeErr
}

func (f *fakeService) MarketBuyBTC(_ context.Context, amount float64, _ pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	f.spotCallCount++
	f.lastSpotAmount = amount
	return f.spotResult, f.spotErr
}

func (f *fakeService) OpenHedge(_ context.Context, _, _ string, _, _ float64, clientOrderID string) (*cexaccount.HedgeOpenResult, error) {
	f.hedgeCallCount++
	f.hedgeClientIDs = append(f.hedgeClientIDs, clientOrderID)
	if f.hedgeFailFirstN > 0 && f.hedgeCallCount <= f.hedgeFailFirstN {
		return nil, errors.New("hedge transient error")
	}
	if f.hedgeErr != nil {
		return nil, f.hedgeErr
	}
	if f.hedgeResult != nil && f.hedgeResult.ClientOrderID == "" {
		f.hedgeResult.ClientOrderID = clientOrderID
	}
	return f.hedgeResult, nil
}

func (f *fakeService) QueryHedgeOrder(_ context.Context, venue, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error) {
	f.queryCallCount++
	if strings.TrimSpace(orderID) != "" {
		if f.queryByOrderErr != nil {
			return nil, f.queryByOrderErr
		}
		if f.queryByOrderResult != nil {
			return f.queryByOrderResult, nil
		}
		return &cexaccount.HedgeOrderStatus{Venue: venue, OrderID: orderID, ClientOrderID: clientOrderID, Status: "filled", FilledBTC: 0.01}, nil
	}
	if f.queryByClientErr != nil {
		return nil, f.queryByClientErr
	}
	if f.queryByClientResult != nil {
		return f.queryByClientResult, nil
	}
	return nil, cexaccount.ErrHedgeOrderNotFound
}

func (f *fakeService) LiveHedgePosition(_ context.Context, venue string) (*cexaccount.HedgeSnapshot, error) {
	idx := f.liveCallCount
	f.liveCallCount++
	if f.liveErr != nil {
		return nil, f.liveErr
	}
	if idx < len(f.livePositions) {
		return f.livePositions[idx], nil
	}
	if len(f.livePositions) > 0 {
		return f.livePositions[len(f.livePositions)-1], nil
	}
	return &cexaccount.HedgeSnapshot{Venue: venue, Side: "flat"}, nil
}

func (f *fakeService) WithdrawSpotToLND(_ context.Context, _ string, amount float64, _, clientRequestID string) (*lnd.WithdrawFromExchangeResult, error) {
	f.withdrawCallCount++
	f.lastWithdrawClientReqID = clientRequestID
	f.lastWithdrawAmount = amount
	return f.withdrawResult, f.withdrawErr
}

func (f *fakeService) WithdrawalAlreadySent(_ context.Context, _, _ string, _ float64, _ string, _ time.Duration) (*cexaccount.WithdrawalStatus, error) {
	f.alreadySentCallCount++
	return f.withdrawAlreadySent, f.withdrawAlreadySentErr
}

// fakeStore is an in-memory transactionStore for asserting per-step persistence.
type fakeStore struct {
	rows   map[uint]*db.Transaction
	nextID uint
}

func newFakeStore() *fakeStore {
	return &fakeStore{rows: map[uint]*db.Transaction{}}
}

func (s *fakeStore) CreateTransaction(tx *db.Transaction) error {
	s.nextID++
	tx.ID = s.nextID
	cp := *tx
	s.rows[tx.ID] = &cp
	return nil
}

func (s *fakeStore) GetTransaction(id uint) (*db.Transaction, error) {
	r, ok := s.rows[id]
	if !ok {
		return nil, fmt.Errorf("transaction %d not found", id)
	}
	cp := *r
	return &cp, nil
}

func (s *fakeStore) UpdateTransaction(tx *db.Transaction) error {
	if tx.ID == 0 {
		return errors.New("id required")
	}
	cp := *tx
	s.rows[tx.ID] = &cp
	return nil
}

func (s *fakeStore) GetActiveHedgelessRefills() ([]db.Transaction, error) {
	var out []db.Transaction
	for _, row := range s.rows {
		if row.TradeMode == cexaccount.TradeModeHedgelessDoubleCollateral && row.BTCPoolRefillStatus != refillRestored {
			out = append(out, *row)
		}
	}
	return out, nil
}

// only returns the single stored row (most persistence tests create exactly one).
func (s *fakeStore) only(t *testing.T) *db.Transaction {
	t.Helper()
	if len(s.rows) != 1 {
		t.Fatalf("expected exactly 1 stored row, got %d", len(s.rows))
	}
	for _, r := range s.rows {
		return r
	}
	return nil
}

func validOrder() Order {
	return Order{
		Provider:         "binance",
		MarketSide:       "bid",
		BTCAmount:        0.01,
		FiatCurrency:     "EUR",
		RequiredCapital:  1000,
		HedgeVenue:       "binance_futures",
		HedgeSide:        "short",
		HedgeNotionalBTC: 0.01,
		Leverage:         10,
		PaymentMethod:    "Revolut",
		ResolvedRoute:    &ResolvedRoute{ConfigVersion: 1, TradeMode: "hedgefull_single_collateral", MarketSide: "bid", Provider: "binance", Settlement: "onchain_hub", NeedsHub: true, BTCAmount: 0.01, FiatCurrency: "EUR", RequiredCapital: 1000, HedgeVenue: "binance_futures", HedgeSide: "short", HedgeNotional: 0.01, Leverage: 10},
	}
}

// persistOrder links a DEX offer so per-step persistence is enabled.
func persistOrder() Order {
	o := validOrder()
	o.OfferID = "offer-1"
	o.Dex = "hodlhodl"
	o.FiatAmount = 500
	return o
}

func happyFake() *fakeService {
	return &fakeService{
		preTradeReport: &pretrade.Report{
			OK:                 true,
			LNDWithdrawAddress: "bc1qtest",
		},
		spotResult: &cexaccount.SpotOrderResult{
			OrderID: "spot-123",
			Status:  "filled",
			Execution: &cexaccount.ExecutionDetail{
				FilledBTC:   0.01,
				AverageRate: 50000,
				Fees:        []cexaccount.FeeLine{{Asset: "EUR", Amount: 0.25}},
			},
		},
		hedgeResult: &cexaccount.HedgeOpenResult{
			Venue:   "binance_futures",
			OrderID: "hedge-456",
			Status:  "filled",
		},
		// A nil-error hedge open is only trusted after the venue confirms the
		// position delta: baseline flat, then the 0.01 BTC short present.
		livePositions: []*cexaccount.HedgeSnapshot{
			{Venue: "binance_futures", Side: "flat"},
			{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
		},
		withdrawResult: &lnd.WithdrawFromExchangeResult{
			WithdrawalID:    "wd-789",
			WalletAddress:   "bc1qtest",
			ClientRequestID: "tradeflow-binance-1",
		},
	}
}

func TestRun_HappyPath(t *testing.T) {
	svc := happyFake()
	tf := New(svc, nil)

	result, err := tf.Run(context.Background(), validOrder())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.SpotBuy.OrderID != "spot-123" {
		t.Errorf("spot order_id: want spot-123, got %s", result.SpotBuy.OrderID)
	}
	if result.SpotBuy.Execution == nil || result.SpotBuy.Execution.FilledBTC != 0.01 {
		t.Errorf("filled_btc: want 0.01, got %+v", result.SpotBuy.Execution)
	}
	if result.Hedge.OrderID != "hedge-456" {
		t.Errorf("hedge order_id: want hedge-456, got %s", result.Hedge.OrderID)
	}
	if result.Withdrawal.WalletAddress != "bc1qtest" {
		t.Errorf("wallet address: want bc1qtest, got %s", result.Withdrawal.WalletAddress)
	}
	if result.Withdrawal.AmountBTC != 0.01 {
		t.Errorf("withdrawal amount should equal FilledBTC (0.01), got %f", result.Withdrawal.AmountBTC)
	}
	if result.Withdrawal.Provider != "binance" {
		t.Errorf("withdrawal provider: want binance, got %s", result.Withdrawal.Provider)
	}
	if result.Withdrawal.CexStatus != "submitted" {
		t.Errorf("withdrawal cex_status: want submitted, got %s", result.Withdrawal.CexStatus)
	}
	if result.Withdrawal.ClientRequestID != "tradeflow-binance-1" {
		t.Errorf("client_request_id: want tradeflow-binance-1, got %s", result.Withdrawal.ClientRequestID)
	}

	// All four service calls must have been made exactly once.
	if svc.preTradeCallCount != 1 {
		t.Errorf("pre-trade check called %d times, want 1", svc.preTradeCallCount)
	}
	if svc.spotCallCount != 1 {
		t.Errorf("spot buy called %d times, want 1", svc.spotCallCount)
	}
	if svc.hedgeCallCount != 1 {
		t.Errorf("hedge open called %d times, want 1", svc.hedgeCallCount)
	}
	if svc.withdrawCallCount != 1 {
		t.Errorf("withdraw called %d times, want 1", svc.withdrawCallCount)
	}
}

func TestRun_PreTradeCheckFails_ShortCircuits(t *testing.T) {
	svc := happyFake()
	svc.preTradeReport = &pretrade.Report{
		OK: false,
		Checks: []cexaccount.CheckResult{
			{Name: "capital", Passed: false, Message: "insufficient balance"},
		},
	}

	_, err := New(svc, nil).Run(context.Background(), validOrder())
	if err == nil {
		t.Fatal("expected error when pre-trade checks fail")
	}
	if svc.spotCallCount != 0 {
		t.Errorf("spot buy must not be called when pre-trade checks fail, called %d times", svc.spotCallCount)
	}
	if svc.hedgeCallCount != 0 {
		t.Errorf("hedge must not be called when pre-trade checks fail, called %d times", svc.hedgeCallCount)
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not be called when pre-trade checks fail, called %d times", svc.withdrawCallCount)
	}
}

func TestRun_PreTradePaymentSetupFails_ShortCircuits(t *testing.T) {
	svc := happyFake()
	svc.preTradeReport = &pretrade.Report{
		OK: false,
		Checks: []cexaccount.CheckResult{
			{Name: "payment_setup", Passed: false, Message: "pre-trade check failed: no Revolut account in Trading Accounts"},
		},
	}

	_, err := New(svc, nil).Run(context.Background(), validOrder())
	if err == nil {
		t.Fatal("expected error when payment setup check fails")
	}
	if !strings.Contains(err.Error(), "payment_setup") && !strings.Contains(err.Error(), "Revolut account") {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc.spotCallCount != 0 {
		t.Errorf("spot buy must not be called when payment setup fails, called %d times", svc.spotCallCount)
	}
}

func TestRun_PreTradeCheckError_ShortCircuits(t *testing.T) {
	svc := happyFake()
	svc.preTradeReport = nil
	svc.preTradeErr = errors.New("db unreachable")

	_, err := New(svc, nil).Run(context.Background(), validOrder())
	if err == nil {
		t.Fatal("expected error on pre-trade check infrastructure failure")
	}
	if svc.spotCallCount != 0 {
		t.Errorf("spot buy must not be called on pre-trade error, called %d times", svc.spotCallCount)
	}
}

func TestRun_SpotBuyFails_SkipsHedgeAndWithdraw(t *testing.T) {
	svc := happyFake()
	svc.spotErr = errors.New("exchange offline")

	_, err := New(svc, nil).Run(context.Background(), validOrder())
	if err == nil {
		t.Fatal("expected error on spot buy failure")
	}
	if svc.hedgeCallCount != 0 {
		t.Errorf("hedge must not be called after spot failure, called %d times", svc.hedgeCallCount)
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not be called after spot failure, called %d times", svc.withdrawCallCount)
	}
}

func TestRun_HedgeFails_SkipsWithdraw(t *testing.T) {
	svc := happyFake()
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{Status: "rejected"}

	svc.hedgeErr = errors.New("futures API error")
	svc.livePositions = nil // venue stays flat: every attempt genuinely failed

	_, err := New(svc, nil).Run(context.Background(), validOrder())
	if err == nil {
		t.Fatal("expected error on hedge failure")
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not be called after hedge failure, called %d times", svc.withdrawCallCount)
	}
	if svc.hedgeCallCount != hedgeMaxAttempts {
		t.Errorf("hedge should be retried %d times, got %d", hedgeMaxAttempts, svc.hedgeCallCount)
	}
}

func TestRun_WithdrawUsesPreTradeAddress(t *testing.T) {
	svc := happyFake()
	var capturedAddr string
	captureService := &captureWithdrawService{fakeService: svc, capturedAddr: &capturedAddr}

	_, err := New(captureService, nil).Run(context.Background(), validOrder())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedAddr != "bc1qtest" {
		t.Errorf("withdraw address: want bc1qtest (from pre-trade report), got %q", capturedAddr)
	}
}

func TestRun_PreTradeOKWithoutAddress_SkipsWithdraw(t *testing.T) {
	svc := happyFake()
	svc.preTradeReport = &pretrade.Report{OK: true}

	_, err := New(svc, nil).Run(context.Background(), validOrder())
	if err == nil {
		t.Fatal("expected error when pre-trade OK but LNDWithdrawAddress is empty")
	}
	if svc.spotCallCount != 0 {
		t.Errorf("spot buy must not run without withdrawal address, called %d times", svc.spotCallCount)
	}
}

// More than the order asked for contradicts the receipt, so the amount is unknown.
func TestRun_OverfillStopsBeforeHedge(t *testing.T) {
	for _, amount := range []float64{0.01000001, 0.02} {
		svc := happyFake()
		svc.spotResult.Execution.FilledBTC = amount
		store := newFakeStore()
		_, err := New(svc, store).Run(context.Background(), persistOrder())
		if err == nil || svc.hedgeCallCount != 0 || svc.withdrawCallCount != 0 || store.only(t).Status != db.StatusCexTradeflowNeedsReview {
			t.Fatalf("unexpected fill %.8f advanced", amount)
		}
	}
}

func TestRun_CoinbaseGrossesUpAndWithdrawsNetTarget(t *testing.T) {
	svc := happyFake()
	svc.spotResult.Execution.FilledBTC = 0.0101
	o := validOrder()
	o.Provider = "coinbase"
	o.HedgeVenue = "coinbase_futures"
	o.CEXWithdrawalFeeBTC = 0.0001
	o.ResolvedRoute.Provider = "coinbase"
	o.ResolvedRoute.HedgeVenue = "coinbase_futures"
	o.ResolvedRoute.CEXWithdrawalFeeBTC = 0.0001
	var withdrawn float64
	result, err := New(&captureWithdrawService{fakeService: svc, capturedAmount: &withdrawn}, nil).Run(context.Background(), o)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if svc.lastSpotAmount != 0.0101 {
		t.Fatalf("spot amount = %.8f, want 0.01010000", svc.lastSpotAmount)
	}
	if withdrawn != 0.01 || result.Withdrawal.AmountBTC != 0.01 {
		t.Fatalf("withdrawn = %.8f, result = %.8f, want net 0.01000000", withdrawn, result.Withdrawal.AmountBTC)
	}
}

func TestRun_CoinbaseShortFillIsHedgedButNotWithdrawn(t *testing.T) {
	svc := happyFake()
	svc.spotResult.Execution.FilledBTC = 0.01005
	o := validOrder()
	o.Provider = "coinbase"
	o.HedgeVenue = "coinbase_futures"
	o.CEXWithdrawalFeeBTC = 0.0001
	o.ResolvedRoute.Provider = "coinbase"
	o.ResolvedRoute.HedgeVenue = "coinbase_futures"
	o.ResolvedRoute.CEXWithdrawalFeeBTC = 0.0001
	_, err := New(svc, nil).Run(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "matching the requested amount") {
		t.Fatalf("error = %v", err)
	}
	if svc.hedgeCallCount != 1 || svc.withdrawCallCount != 0 {
		t.Fatalf("hedge=%d withdraw=%d, want one hedge and no withdrawal", svc.hedgeCallCount, svc.withdrawCallCount)
	}
}

func TestRun_PersistedCoinbaseShortFillIsParkedForReview(t *testing.T) {
	svc := happyFake()
	svc.spotResult.Execution.FilledBTC = 0.01005
	o := persistOrder()
	o.Provider = "coinbase"
	o.HedgeVenue = "coinbase_futures"
	o.CEXWithdrawalFeeBTC = 0.0001
	o.ResolvedRoute.Provider = "coinbase"
	o.ResolvedRoute.HedgeVenue = "coinbase_futures"
	o.ResolvedRoute.CEXWithdrawalFeeBTC = 0.0001
	store := newFakeStore()
	_, err := New(svc, store).Run(context.Background(), o)
	if err == nil {
		t.Fatal("expected short-fill error")
	}
	if row := store.only(t); row.Status != db.StatusCexTradeflowNeedsReview {
		t.Fatalf("status = %s, want %s", row.Status, db.StatusCexTradeflowNeedsReview)
	}
}

// captureWithdrawService wraps fakeService and captures withdraw call arguments.
type captureWithdrawService struct {
	*fakeService
	capturedAmount *float64
	capturedAddr   *string
}

func (c *captureWithdrawService) WithdrawSpotToLND(_ context.Context, _ string, amountBTC float64, lndAddr, _ string) (*lnd.WithdrawFromExchangeResult, error) {
	if c.capturedAmount != nil {
		*c.capturedAmount = amountBTC
	}
	if c.capturedAddr != nil {
		*c.capturedAddr = lndAddr
	}
	return c.fakeService.withdrawResult, c.fakeService.withdrawErr
}

func TestRun_AskSideNotImplemented(t *testing.T) {
	o := validOrder()
	o.MarketSide = "ask"
	_, err := New(&fakeService{}, nil).Run(context.Background(), o)
	if err == nil {
		t.Fatal("expected error for ask market side")
	}
	if !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("expected not-implemented error, got: %v", err)
	}
}

func TestRun_UnsupportedMarketSideRejected(t *testing.T) {
	o := validOrder()
	o.MarketSide = "unknown"
	_, err := New(&fakeService{}, nil).Run(context.Background(), o)
	if err == nil {
		t.Fatal("expected error for unsupported market side")
	}
}

func TestRun_BisqPlanFundsDepositAndFees(t *testing.T) {
	svc := happyFake()
	svc.spotResult.Execution.FilledBTC = 0.0116
	svc.spotResult.Execution.FilledFiat = 579.75
	order := persistOrder()
	order.Dex = "bisq"
	order.BTCAmount = 0.01
	order.FiatAmount = 550
	order.HedgeNotionalBTC = 0.01
	order.ResolvedRoute.Settlement = "onchain_direct"
	order.ResolvedRoute.NeedsHub = false
	order.ResolvedRoute.CostInputs.ReferencePrice = 50000
	order.ResolvedRoute.FiatAmount = 550
	order.ResolvedRoute.NetPremiumPercent = 6
	order.ResolvedRoute.RequiredCapital = 700
	order.BisqPlan = &db.BisqExecutionPlan{MaxCexFiatSpend: 700,
		TradeAmountSats:     1_000_000,
		SecurityDepositSats: 150_000,
		TakerFeeSats:        8_000,
		MiningFeeSats:       2_000,
		TotalToPaySats:      1_160_000,
		PaymentAccountID:    "acct-9",
		FundingAddress:      "bc1qdesignated",
		FiatAmount:          550,
	}
	store := newFakeStore()
	result, err := New(svc, store).Run(context.Background(), order)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if mathAbs(svc.lastSpotAmount-0.0116) > 1e-12 {
		t.Fatalf("spot buy = %.8f, want 0.01160000 (principal+deposit+fees)", svc.lastSpotAmount)
	}
	if mathAbs(svc.lastWithdrawAmount-0.0116) > 1e-12 {
		t.Fatalf("withdraw = %.8f, want 0.01160000", svc.lastWithdrawAmount)
	}
	if result.Withdrawal.WalletAddress != "bc1qtest" {
		t.Fatalf("withdraw result address = %q", result.Withdrawal.WalletAddress)
	}
	row := store.only(t)
	if row.DestinationAddress != "bc1qdesignated" {
		t.Fatalf("persisted destination = %q, want designated Bisq address", row.DestinationAddress)
	}
	meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil || meta.BisqExecution == nil {
		t.Fatalf("bisq execution metadata missing: %+v %v", meta.BisqExecution, err)
	}
	if meta.BisqExecution.TradeAmountSats != 1_000_000 {
		t.Fatalf("stored trade amount = %d", meta.BisqExecution.TradeAmountSats)
	}
	if mathAbs(row.FiatAmount-550) > 1e-9 {
		t.Fatalf("persisted fiat = %v, want Bisq volume 550", row.FiatAmount)
	}
}

func TestRun_BisqShortFillDoesNotChangeTakeAmount(t *testing.T) {
	svc := happyFake()
	svc.spotResult.Execution.FilledBTC = 0.01
	order := persistOrder()
	order.Dex = "bisq"
	order.ResolvedRoute.Settlement = "onchain_direct"
	order.ResolvedRoute.NeedsHub = false
	order.ResolvedRoute.CostInputs.ReferencePrice = 50000
	order.ResolvedRoute.FiatAmount = 550
	order.ResolvedRoute.NetPremiumPercent = 6
	order.ResolvedRoute.RequiredCapital = 700
	order.BisqPlan = &db.BisqExecutionPlan{MaxCexFiatSpend: 700, TotalToPaySats: 1_160_000, TradeAmountSats: 1_000_000, FundingAddress: "bc1qdesignated"}
	_, err := New(svc, newFakeStore()).Run(context.Background(), order)
	if err == nil {
		t.Fatal("expected short-fill review error")
	}
	if svc.hedgeCallCount != 1 || svc.withdrawCallCount != 0 {
		t.Fatalf("hedge/withdraw = %d/%d, want 1/0 after short fill", svc.hedgeCallCount, svc.withdrawCallCount)
	}
}

func mathAbs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func TestRun_ValidationRejectsZeroBTC(t *testing.T) {
	o := validOrder()
	o.BTCAmount = 0
	_, err := New(&fakeService{}, nil).Run(context.Background(), o)
	if err == nil {
		t.Fatal("expected validation error for zero BTCAmount")
	}
}

// --- Per-step persistence -------------------------------------------------

func TestRun_Persist_HappyPath_FinalStatus(t *testing.T) {
	svc := happyFake()
	store := newFakeStore()

	result, err := New(svc, store).Run(context.Background(), persistOrder())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.TransactionID == 0 {
		t.Fatal("expected a persisted transaction id on the result")
	}
	row := store.only(t)
	if row.Status != db.StatusCexCryptoWithdrawalInitiated {
		t.Errorf("final status: want %s, got %s", db.StatusCexCryptoWithdrawalInitiated, row.Status)
	}
	if row.CexBitcoinAmount != 0.01 {
		t.Errorf("CexBitcoinAmount: want 0.01, got %f", row.CexBitcoinAmount)
	}
	if len(row.CexCounterPositionOpenDetails) == 0 {
		t.Error("expected hedge open details to be persisted")
	}
	// Withdrawal idempotency key must be derived from the transaction id.
	wantKey := fmt.Sprintf("tradeflow-%d", result.TransactionID)
	if svc.lastWithdrawClientReqID != wantKey {
		t.Errorf("withdraw client req id: want %s, got %s", wantKey, svc.lastWithdrawClientReqID)
	}
}

func TestRun_Persist_HedgeExhausted_MarksNeedsReview(t *testing.T) {
	svc := happyFake()
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{Status: "rejected"}

	svc.hedgeErr = errors.New("futures down") // always fails; live stays flat
	svc.livePositions = nil
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil {
		t.Fatal("expected error when hedge cannot be opened")
	}
	if svc.hedgeCallCount != hedgeMaxAttempts {
		t.Errorf("hedge attempts: want %d, got %d", hedgeMaxAttempts, svc.hedgeCallCount)
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not run after hedge failure, called %d", svc.withdrawCallCount)
	}
	row := store.only(t)
	if row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s, got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

func TestRun_Persist_HedgeRetrySucceeds(t *testing.T) {
	svc := happyFake()
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{Status: "rejected"}

	svc.hedgeFailFirstN = 1 // first attempt fails, second succeeds
	// Baseline flat, still flat after the failed attempt (so it retries), then the
	// short present to confirm the successful open.
	svc.livePositions = []*cexaccount.HedgeSnapshot{
		{Venue: "binance_futures", Side: "flat"},
		{Venue: "binance_futures", Side: "flat"},
		{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
	}
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc.hedgeCallCount != 2 {
		t.Errorf("hedge should succeed on the 2nd attempt, got %d calls", svc.hedgeCallCount)
	}
	// LiveHedgePosition is consulted for the baseline and after the failed attempt.
	if svc.liveCallCount < 2 {
		t.Errorf("expected live position to be consulted >=2 times, got %d", svc.liveCallCount)
	}
	row := store.only(t)
	if row.Status != db.StatusCexCryptoWithdrawalInitiated {
		t.Errorf("final status: want %s, got %s", db.StatusCexCryptoWithdrawalInitiated, row.Status)
	}
}

func TestRun_Persist_HedgeErrorButPositionOpen_NoDoubleOpen(t *testing.T) {
	svc := happyFake()
	svc.hedgeErr = errors.New("lost confirmation") // call errors every time...
	// ...but this trade's order actually filled: the order query proves it and
	// the live position is consistent (baseline flat, then open).
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{
		Venue: "binance_futures", OrderID: "hedge-attr-1", Status: "filled", FilledBTC: 0.01,
	}
	svc.livePositions = []*cexaccount.HedgeSnapshot{
		{Venue: "binance_futures", Side: "flat"},
		{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
	}
	store := newFakeStore()

	result, err := New(svc, store).Run(context.Background(), persistOrder())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc.hedgeCallCount != 1 {
		t.Errorf("must not re-open hedge once this trade's order is proven filled; got %d calls", svc.hedgeCallCount)
	}
	if result.Hedge.Status != "open_reconciled_after_error" {
		t.Errorf("hedge status: want open_reconciled_after_error, got %s", result.Hedge.Status)
	}
	if result.Hedge.OrderID != "hedge-attr-1" || result.Hedge.BTCNotional != 0.01 {
		t.Errorf("attribution: want order hedge-attr-1 / 0.01 BTC, got %+v", result.Hedge)
	}
	row := store.only(t)
	if row.Status != db.StatusCexCryptoWithdrawalInitiated {
		t.Errorf("final status: want %s, got %s", db.StatusCexCryptoWithdrawalInitiated, row.Status)
	}
}

func TestRun_Persist_HedgeUnknownAfterTimeoutParks(t *testing.T) {
	for _, side := range []string{"flat", "short"} {
		svc := happyFake()
		svc.hedgeFailFirstN = 1
		if side == "flat" {
			svc.livePositions = nil
		}
		store := newFakeStore()
		_, err := New(svc, store).Run(context.Background(), persistOrder())
		if err == nil || svc.hedgeCallCount != 1 || svc.withdrawCallCount != 0 || store.only(t).Status != db.StatusHedgeFailedNeedsReview {
			t.Fatalf("ambiguous %s placement retried or advanced", side)
		}
	}
}

func TestRun_Persist_WithdrawalFails_StaysAtTradeSuccessful(t *testing.T) {
	svc := happyFake()
	svc.withdrawErr = errors.New("withdrawal endpoint 500")
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil {
		t.Fatal("expected error when withdrawal fails")
	}
	row := store.only(t)
	if row.Status != db.StatusCexTradeSuccessful {
		t.Errorf("status after withdrawal failure: want %s (hedge done, retryable), got %s", db.StatusCexTradeSuccessful, row.Status)
	}
}

func TestRecordSpotBuy_PersistsCexTransactionFee(t *testing.T) {
	svc := happyFake()
	store := newFakeStore()
	order := persistOrder() // FiatCurrency "EUR"
	id, err := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
	if err != nil {
		t.Fatalf("createTradeflowRow: %v", err)
	}
	if err := recordSpotBuy(store, id, svc.spotResult, 0.01); err != nil {
		t.Fatalf("recordSpotBuy: %v", err)
	}
	row, err := store.GetTransaction(id)
	if err != nil {
		t.Fatalf("GetTransaction: %v", err)
	}
	// Fixture spot fill has a 0.25 EUR fee line; it should land in the dedicated column.
	if row.CexTransactionFee != 0.25 {
		t.Errorf("cex_transaction_fee: want 0.25 (EUR fee line), got %v", row.CexTransactionFee)
	}
}

// --- Recovery -------------------------------------------------------------

// tradeSuccessfulRow builds a persisted row at CexTradeSuccessful (spot + hedge
// recorded, withdrawal not yet sent) using the real persist helpers.
func tradeSuccessfulRow(t *testing.T, store *fakeStore, svc *fakeService) *db.Transaction {
	t.Helper()
	order := persistOrder()
	id, err := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
	if err != nil {
		t.Fatalf("createTradeflowRow: %v", err)
	}
	if err := recordSpotBuy(store, id, svc.spotResult, 0.01); err != nil {
		t.Fatalf("recordSpotBuy: %v", err)
	}
	if err := recordHedge(store, id, order, svc.spotResult, svc.hedgeResult); err != nil {
		t.Fatalf("recordHedge: %v", err)
	}
	tx, err := store.GetTransaction(id)
	if err != nil {
		t.Fatalf("GetTransaction: %v", err)
	}
	return tx
}

func TestResumeWithdrawal_MissingHistoryParksWithoutResend(t *testing.T) {
	svc, store := happyFake(), newFakeStore()
	tx := tradeSuccessfulRow(t, store, svc)
	if err := New(svc, store).ResumeWithdrawal(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if svc.alreadySentCallCount != 1 || svc.withdrawCallCount != 0 || store.only(t).Status != db.StatusCexTradeflowNeedsReview {
		t.Fatal("missing history must park")
	}
}

func TestResumeWithdrawal_HistoryMatch_NoResend(t *testing.T) {
	svc := happyFake()
	svc.withdrawAlreadySent = &cexaccount.WithdrawalStatus{WithdrawalID: "existing-1", CexStatus: "processing"}
	store := newFakeStore()
	tx := tradeSuccessfulRow(t, store, svc)

	if err := New(svc, store).ResumeWithdrawal(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("must NOT resend when a matching withdrawal already exists, got %d", svc.withdrawCallCount)
	}
	if row := store.only(t); row.Status != db.StatusCexCryptoWithdrawalInitiated {
		t.Errorf("status: want %s, got %s", db.StatusCexCryptoWithdrawalInitiated, row.Status)
	}
}

func TestResumeFromTradeflowStarted_SpotKnown_ResumesHedge(t *testing.T) {
	svc := happyFake()
	svc.livePositions = append([]*cexaccount.HedgeSnapshot{{Side: "flat"}}, svc.livePositions...)
	store := newFakeStore()
	order := persistOrder()
	id, _ := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
	if err := recordSpotBuy(store, id, svc.spotResult, 0.01); err != nil {
		t.Fatalf("recordSpotBuy: %v", err)
	}
	tx, _ := store.GetTransaction(id)

	if err := New(svc, store).ResumeFromTradeflowStarted(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc.spotCallCount != 0 {
		t.Errorf("must NOT re-buy spot during recovery, got %d", svc.spotCallCount)
	}
	if svc.hedgeCallCount < 1 {
		t.Errorf("hedge should be opened, got %d calls", svc.hedgeCallCount)
	}
	if row := store.only(t); row.Status != db.StatusCexTradeSuccessful {
		t.Errorf("status: want %s, got %s", db.StatusCexTradeSuccessful, row.Status)
	}
}

func TestResumeFromTradeflowStarted_SpotUnknown_ParksForReview(t *testing.T) {
	svc := happyFake()
	store := newFakeStore()
	order := persistOrder()
	id, _ := createTradeflowRow(store, order, "bc1qtest", "onchain_hub") // no spot recorded
	tx, _ := store.GetTransaction(id)

	if err := New(svc, store).ResumeFromTradeflowStarted(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc.spotCallCount != 0 || svc.hedgeCallCount != 0 {
		t.Errorf("must not buy or hedge when spot outcome unknown (spot=%d hedge=%d)", svc.spotCallCount, svc.hedgeCallCount)
	}
	if row := store.only(t); row.Status != db.StatusCexTradeflowNeedsReview {
		t.Errorf("status: want %s, got %s", db.StatusCexTradeflowNeedsReview, row.Status)
	}
}

func hedgeFailedRow(t *testing.T, store *fakeStore, svc *fakeService) *db.Transaction {
	t.Helper()
	order := persistOrder()
	id, _ := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
	if err := recordSpotBuy(store, id, svc.spotResult, 0.01); err != nil {
		t.Fatalf("recordSpotBuy: %v", err)
	}
	if err := recordHedgeAttempt(store, id, db.HedgeAttemptMeta{Attempt: 1, ClientOrderID: "tf-1-h1", Venue: "binance_futures"}); err != nil {
		t.Fatalf("recordHedgeAttempt: %v", err)
	}
	if err := markHedgeFailed(store, id, svc.spotResult, errors.New("hedge unavailable")); err != nil {
		t.Fatalf("markHedgeFailed: %v", err)
	}
	tx, _ := store.GetTransaction(id)
	return tx
}

func TestRecoverHedge_OwnOrderFilled_Advances(t *testing.T) {
	svc := happyFake()
	// This trade's logged order filled and the live position covers it.
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{
		Venue: "binance_futures", OrderID: "hedge-rec-1", ClientOrderID: "tf-1-h1", Status: "filled", FilledBTC: 0.01,
	}
	svc.livePositions = []*cexaccount.HedgeSnapshot{{Venue: "binance_futures", Side: "short", SizeBTC: 0.01}}
	store := newFakeStore()
	tx := hedgeFailedRow(t, store, svc)

	if err := New(svc, store).RecoverHedge(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	row := store.only(t)
	if row.Status != db.StatusCexTradeSuccessful {
		t.Fatalf("status: want %s, got %s", db.StatusCexTradeSuccessful, row.Status)
	}
	var bundle struct {
		Hedge *cexaccount.HedgeOpenResult `json:"hedge"`
	}
	if err := json.Unmarshal(row.CexTransactionDetails, &bundle); err != nil {
		t.Fatalf("unmarshal hedge bundle: %v", err)
	}
	if bundle.Hedge == nil || bundle.Hedge.OrderID != "hedge-rec-1" || bundle.Hedge.BTCNotional != 0.01 {
		t.Fatalf("recovered hedge must attribute this trade's order, got %+v", bundle.Hedge)
	}
}

func TestRecoverHedge_PositionOpenButOwnOrderAbsent_StaysForReview(t *testing.T) {
	// The aggregate position shows a full short, but this trade's logged order
	// provably never landed: the position belongs to another trade and must
	// never be recorded as this trade's hedge.
	svc := happyFake()
	svc.queryByClientErr = nil // default: ErrHedgeOrderNotFound
	svc.livePositions = []*cexaccount.HedgeSnapshot{{Venue: "binance_futures", Side: "short", SizeBTC: 0.01}}
	store := newFakeStore()
	tx := hedgeFailedRow(t, store, svc)

	if err := New(svc, store).RecoverHedge(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s (unchanged), got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

func TestRecoverHedge_NoLoggedAttempts_StaysForReview(t *testing.T) {
	// Without logged attempt ids there is no order-level proof possible — not
	// even a matching aggregate position may advance the row.
	svc := happyFake()
	svc.livePositions = []*cexaccount.HedgeSnapshot{{Venue: "binance_futures", Side: "short", SizeBTC: 0.01}}
	store := newFakeStore()
	order := persistOrder()
	id, _ := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
	if err := recordSpotBuy(store, id, svc.spotResult, 0.01); err != nil {
		t.Fatalf("recordSpotBuy: %v", err)
	}
	if err := markHedgeFailed(store, id, svc.spotResult, errors.New("hedge unavailable")); err != nil {
		t.Fatalf("markHedgeFailed: %v", err)
	}
	tx, _ := store.GetTransaction(id)

	if err := New(svc, store).RecoverHedge(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s (unchanged), got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
	if svc.queryCallCount != 0 {
		t.Errorf("no order query is possible without logged attempts, got %d", svc.queryCallCount)
	}
}

func TestRecoverHedge_AmbiguousOrderQuery_StaysForReview(t *testing.T) {
	svc := happyFake()
	svc.queryByClientErr = errors.New("venue timeout")
	svc.livePositions = []*cexaccount.HedgeSnapshot{{Venue: "binance_futures", Side: "short", SizeBTC: 0.01}}
	store := newFakeStore()
	tx := hedgeFailedRow(t, store, svc)

	if err := New(svc, store).RecoverHedge(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s (unchanged), got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

func TestRecoverHedge_StillFlat_StaysForReview(t *testing.T) {
	svc := happyFake() // LiveHedgePosition defaults to flat
	svc.livePositions = nil
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{
		Venue: "binance_futures", Status: "cancelled", FilledBTC: 0,
	}
	store := newFakeStore()
	tx := hedgeFailedRow(t, store, svc)

	if err := New(svc, store).RecoverHedge(context.Background(), tx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s (unchanged), got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

// --- Hedge fill confirmation -----------------------------------------------

func TestRun_Persist_HedgePlacedButFillUnconfirmed_ParksWithoutWithdrawal(t *testing.T) {
	svc := happyFake()
	svc.livePositions = nil // venue stays flat despite the placement receipt
	svc.queryByOrderResult = &cexaccount.HedgeOrderStatus{
		Venue: "binance_futures", OrderID: "hedge-456", Status: "open", FilledBTC: 0,
	}
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil || !strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("expected unconfirmed-fill error, got %v", err)
	}
	if svc.hedgeCallCount != 1 {
		t.Errorf("must not retry a placed-but-unconfirmed hedge (double-hedge risk); got %d calls", svc.hedgeCallCount)
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not run without a confirmed hedge, called %d", svc.withdrawCallCount)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s, got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

func TestRun_Persist_HedgeNilResult_FailsClosed(t *testing.T) {
	svc := happyFake()
	svc.hedgeResult = nil // OpenHedge returns (nil, nil): must error, never panic or advance
	svc.livePositions = nil
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil {
		t.Fatal("expected error for nil hedge result")
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not run without a hedge result, called %d", svc.withdrawCallCount)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s, got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

func TestRecordHedge_NilHedge_FailsClosed(t *testing.T) {
	svc := happyFake()
	store := newFakeStore()
	order := persistOrder()
	id, err := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
	if err != nil {
		t.Fatalf("createTradeflowRow: %v", err)
	}
	if err := recordHedge(store, id, order, svc.spotResult, nil); err == nil {
		t.Fatal("expected error for nil hedge")
	}
	row, err := store.GetTransaction(id)
	if err != nil {
		t.Fatalf("GetTransaction: %v", err)
	}
	if row.Status != db.StatusCexTradeflowStarted {
		t.Errorf("status: want %s (unchanged), got %s", db.StatusCexTradeflowStarted, row.Status)
	}
}

// --- Ambiguity parks: no auto-retry, no auto-advance --------------------------

func TestRun_Persist_HedgeBaselineUnknown_ParksWithoutPlacing(t *testing.T) {
	svc := happyFake()
	svc.liveErr = errors.New("venue unreachable") // baseline unreadable
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil || !strings.Contains(err.Error(), "baseline unknown") {
		t.Fatalf("expected baseline-unknown park, got %v", err)
	}
	if svc.hedgeCallCount != 0 {
		t.Errorf("no order may be placed without a baseline, got %d calls", svc.hedgeCallCount)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s, got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

func TestRun_Persist_HedgeErrorPlusLiveQueryError_ParksWithoutRetry(t *testing.T) {
	// The double-open: placement errored and the live check errored too, so the
	// order may or may not have landed. Retrying could open a second hedge.
	svc := happyFake()
	svc.hedgeErr = errors.New("gateway timeout")
	svc.queryByClientErr = errors.New("venue timeout") // order outcome unknown...
	svc.livePositions = []*cexaccount.HedgeSnapshot{{Venue: "binance_futures", Side: "flat"}}
	store := newFakeStore()

	// ...and the position unreadable past the baseline: fail every live call
	// except the first via a wrapping service.
	wrapped := &failLiveAfterBaseline{fakeService: svc}
	_, err := New(wrapped, store).Run(context.Background(), persistOrder())
	if err == nil {
		t.Fatal("expected park error when execution is ambiguous")
	}
	if svc.hedgeCallCount != 1 {
		t.Errorf("ambiguous execution must not be retried; got %d hedge calls", svc.hedgeCallCount)
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not run after an ambiguous hedge, called %d", svc.withdrawCallCount)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s, got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

// failLiveAfterBaseline serves the first live query (baseline) then fails the rest.
type failLiveAfterBaseline struct {
	*fakeService
}

func (f *failLiveAfterBaseline) LiveHedgePosition(ctx context.Context, venue string) (*cexaccount.HedgeSnapshot, error) {
	if f.fakeService.liveCallCount > 0 {
		f.fakeService.liveCallCount++
		return nil, errors.New("venue timeout")
	}
	return f.fakeService.LiveHedgePosition(ctx, venue)
}

func TestRun_Persist_HedgeErrorPlusOrderQueryError_ParksWithoutRetry(t *testing.T) {
	// Placement errored; the order query fails so the outcome is unknown even
	// though the live position reads flat. A flat aggregate read cannot prove a
	// timed-out order never landed (propagation lag), so no retry.
	svc := happyFake()
	svc.hedgeErr = errors.New("gateway timeout")
	svc.queryByClientErr = errors.New("order lookup timeout")
	svc.livePositions = nil // flat
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil {
		t.Fatal("expected park error when the order outcome is unknown")
	}
	if svc.hedgeCallCount != 1 {
		t.Errorf("unknown order outcome must not be retried; got %d hedge calls", svc.hedgeCallCount)
	}
	if row := store.only(t); row.Status != db.StatusHedgeFailedNeedsReview {
		t.Errorf("status: want %s, got %s", db.StatusHedgeFailedNeedsReview, row.Status)
	}
}

func TestRun_Persist_HedgeDeadOrder_RetriesWithFreshID(t *testing.T) {
	// The failed attempt's order is provably dead (rejected, zero fill) and the
	// live read is clean: a retry with a fresh client id is safe.
	svc := happyFake()
	svc.livePositions = append([]*cexaccount.HedgeSnapshot{{Side: "flat"}}, svc.livePositions...)
	svc.hedgeFailFirstN = 1
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{
		Venue: "binance_futures", Status: "rejected", FilledBTC: 0,
	}
	store := newFakeStore()

	if _, err := New(svc, store).Run(context.Background(), persistOrder()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc.hedgeCallCount != 2 {
		t.Fatalf("dead order should allow one retry, got %d calls", svc.hedgeCallCount)
	}
	if svc.hedgeClientIDs[0] == svc.hedgeClientIDs[1] {
		t.Fatalf("retry reused client id %q", svc.hedgeClientIDs[0])
	}
}

func TestRun_Persist_HedgeShortFill_ParksWithoutRetryOrWithdraw(t *testing.T) {
	// Our order filled, but short of the notional: advancing would under-hedge,
	// and retrying could over-hedge if the remainder fills late. Park.
	svc := happyFake()
	svc.livePositions = []*cexaccount.HedgeSnapshot{
		{Venue: "binance_futures", Side: "flat"},
		{Venue: "binance_futures", Side: "short", SizeBTC: 0.005},
	}
	svc.queryByOrderResult = &cexaccount.HedgeOrderStatus{
		Venue: "binance_futures", OrderID: "hedge-456", Status: "partially_filled", FilledBTC: 0.005,
	}
	store := newFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil {
		t.Fatal("expected park error on short fill")
	}
	if svc.hedgeCallCount != 1 {
		t.Errorf("short-filled order must not be retried; got %d calls", svc.hedgeCallCount)
	}
	if svc.withdrawCallCount != 0 {
		t.Errorf("withdraw must not run on a short fill, called %d", svc.withdrawCallCount)
	}
}

func TestRun_Persist_HedgeNilResult_ParksWithoutRetry(t *testing.T) {
	// (nil, nil) proves nothing about whether an order left the venue.
	svc := happyFake()
	svc.hedgeResult = nil
	svc.livePositions = nil
	store := newFakeStore()

	if _, err := New(svc, store).Run(context.Background(), persistOrder()); err == nil {
		t.Fatal("expected error for nil hedge result")
	}
	if svc.hedgeCallCount != 1 {
		t.Errorf("nil receipt must not be retried; got %d calls", svc.hedgeCallCount)
	}
}

// --- Durable per-trade client order ids ---------------------------------------

func TestRun_Persist_HedgeAttemptIDsLoggedBeforePlacement(t *testing.T) {
	svc := happyFake()
	svc.queryByClientResult = &cexaccount.HedgeOrderStatus{Status: "rejected"}

	svc.hedgeFailFirstN = 1 // two attempts, two logged ids
	svc.livePositions = append([]*cexaccount.HedgeSnapshot{{Side: "flat"}}, svc.livePositions...)
	store := newFakeStore()

	result, err := New(svc, store).Run(context.Background(), persistOrder())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	row := store.only(t)
	meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil {
		t.Fatalf("parse meta: %v", err)
	}
	if len(meta.HedgeAttempts) != 2 {
		t.Fatalf("want 2 logged hedge attempts, got %+v", meta.HedgeAttempts)
	}
	wantFirst := fmt.Sprintf("tf-%d-h1", result.TransactionID)
	wantSecond := fmt.Sprintf("tf-%d-h2", result.TransactionID)
	if meta.HedgeAttempts[0].ClientOrderID != wantFirst || meta.HedgeAttempts[1].ClientOrderID != wantSecond {
		t.Fatalf("attempt ids = %q/%q, want %q/%q",
			meta.HedgeAttempts[0].ClientOrderID, meta.HedgeAttempts[1].ClientOrderID, wantFirst, wantSecond)
	}
	if meta.HedgeAttempts[1].OrderID != "hedge-456" {
		t.Fatalf("second attempt should carry the venue order id, got %+v", meta.HedgeAttempts[1])
	}
	if len(svc.hedgeClientIDs) != 2 || svc.hedgeClientIDs[0] != wantFirst || svc.hedgeClientIDs[1] != wantSecond {
		t.Fatalf("placed client ids = %q, want logged ids", svc.hedgeClientIDs)
	}
}

func TestResumeFromTradeflowStartedReconcilesPriorPlacement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status *cexaccount.HedgeOrderStatus
		want   db.TransactionStatus
	}{
		{"filled", &cexaccount.HedgeOrderStatus{OrderID: "previous", Side: "short", Status: "filled", FilledBTC: 0.01}, db.StatusCexTradeSuccessful},
		{"unknown", nil, db.StatusHedgeFailedNeedsReview},
		{"working", &cexaccount.HedgeOrderStatus{Status: "partially_filled", Side: "short", FilledBTC: 0.0099}, db.StatusHedgeFailedNeedsReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, order := happyFake(), newFakeStore(), persistOrder()
			id, err := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
			if err != nil {
				t.Fatal(err)
			}
			if err := recordSpotBuy(store, id, svc.spotResult, 0.01); err != nil {
				t.Fatal(err)
			}
			if err := recordHedgeAttempt(store, id, db.HedgeAttemptMeta{Attempt: 1, ClientOrderID: hedgeClientOrderID(id, 1), Venue: order.HedgeVenue}); err != nil {
				t.Fatal(err)
			}
			svc.queryByClientResult = tc.status
			svc.livePositions = []*cexaccount.HedgeSnapshot{{Side: "short", SizeBTC: 0.01}}
			if err := New(svc, store).ResumeFromTradeflowStarted(context.Background(), store.only(t)); err != nil {
				t.Fatal(err)
			}
			if svc.hedgeCallCount != 0 || svc.queryCallCount != 1 || store.only(t).Status != tc.want {
				t.Fatalf("placement=%v queries=%d status=%s", svc.hedgeClientIDs, svc.queryCallCount, store.only(t).Status)
			}
		})
	}
}

func TestHedgeClientOrderIDFitsEveryVenue(t *testing.T) {
	// INTX allows at most 18 chars; Binance's charset covers [./A-Z:/a-z0-9_-].
	for _, txID := range []uint{0, 1, 42, 999999999} {
		for attempt := 1; attempt <= hedgeMaxAttempts; attempt++ {
			id := hedgeClientOrderID(txID, attempt)
			if len(id) > 18 {
				t.Fatalf("id %q exceeds 18 chars", id)
			}
			for _, r := range id {
				if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
					t.Fatalf("id %q uses %q, outside the venue charset", id, r)
				}
			}
		}
	}
	if hedgeClientOrderID(7, 1) != hedgeClientOrderID(7, 1) {
		t.Fatal("attempt keys must be deterministic per (tx, attempt)")
	}
	if hedgeClientOrderID(7, 1) == hedgeClientOrderID(7, 2) {
		t.Fatal("attempt keys must differ per attempt")
	}
	// Absurd ids still produce a short deterministic key, never an overlong one.
	huge := hedgeClientOrderID(18446744073709551615, 3)
	if len(huge) > 18 || huge != hedgeClientOrderID(18446744073709551615, 3) {
		t.Fatalf("huge tx id produced %q", huge)
	}
	if ephemeralHedgeBase() == ephemeralHedgeBase() {
		t.Fatal("ephemeral bases must differ per invocation")
	}
	if len(ephemeralHedgeBase()+"-1") > 18 {
		t.Fatal("ephemeral attempt key exceeds 18 chars")
	}
}

func TestRunParksUnconfirmedSpotBeforeHedgeOrWithdrawal(t *testing.T) {
	for _, kind := range []string{"nil", "no execution", "missing ID", "zero", "unknown", "incomplete", "partial"} {
		t.Run(kind, func(t *testing.T) {
			svc, store := happyFake(), newFakeStore()
			switch kind {
			case "nil":
				svc.spotResult = nil
			case "no execution":
				svc.spotResult.Execution = nil
			case "missing ID":
				svc.spotResult.OrderID = ""
			case "zero":
				svc.spotResult.Execution.FilledBTC = 0
			case "unknown":
				svc.spotResult.Execution.OrderStatus = "unknown"
			case "incomplete":
				svc.spotResult.Execution.PollIncomplete = true
			case "partial":
				svc.spotResult.Execution.OrderStatus = "partially_filled"
			}
			tf := New(svc, store)
			if _, err := tf.Run(context.Background(), persistOrder()); err == nil {
				t.Fatal("unconfirmed buy succeeded")
			}
			row := store.only(t)
			if row.Status != db.StatusCexTradeflowNeedsReview || row.CexBitcoinAmount != 0 {
				t.Fatalf("unconfirmed buy recorded as %s, amount=%f", row.Status, row.CexBitcoinAmount)
			}
			if svc.spotResult != nil && svc.spotResult.OrderID != "" && !strings.Contains(string(row.CexTransactionDetails), svc.spotResult.OrderID) {
				t.Fatal("lost order ID")
			}
			// A legacy Started row with this receipt must also fail closed.
			row.Status = db.StatusCexTradeflowStarted
			if err := tf.ResumeFromTradeflowStarted(context.Background(), row); err != nil {
				t.Fatal(err)
			}
			if store.only(t).Status != db.StatusCexTradeflowNeedsReview || svc.spotCallCount != 1 || svc.hedgeCallCount+svc.withdrawCallCount != 0 {
				t.Fatal("unconfirmed spot triggered further activity")
			}
		})
	}
}

func TestHedgeShortByOneLotDoesNotAdvance(t *testing.T) {
	svc, store := happyFake(), newFakeStore()
	svc.queryByOrderResult = &cexaccount.HedgeOrderStatus{OrderID: "hedge-456", Side: "short", Status: "filled", FilledBTC: 0.00999}
	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil || svc.withdrawCallCount != 0 || store.only(t).Status != db.StatusHedgeFailedNeedsReview {
		t.Fatal("unexpected lot size advanced")
	}
}

func (*fakeStore) LockExecution(context.Context) (func(), error)       { return func() {}, nil }
func (*fakeStore) BeginTrade(context.Context, float64) (func(), error) { return func() {}, nil }

func (*fakeService) PrepareHedge(context.Context, pretrade.Params) error         { return nil }
func (*fakeService) CheckHedgeInstrument(context.Context, string, float64) error { return nil }
func (*fakeService) CheckBinanceWithdrawal(context.Context, float64, float64, float64) error {
	return nil
}
func (*fakeService) CheckSpotSize(float64) error { return nil }

type unavailableHedge struct{ *fakeService }

func (*unavailableHedge) CheckHedgeInstrument(context.Context, string, float64) error {
	return errors.New("instrument suspended")
}
func TestHedgePreflightStopsBeforeSpot(t *testing.T) {
	svc := &unavailableHedge{happyFake()}
	store := newFakeStore()
	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil || svc.spotCallCount != 0 || len(store.rows) != 0 {
		t.Fatal("unavailable hedge allowed trade")
	}
}

type blockedStore struct{ *fakeStore }

func (*blockedStore) BeginTrade(context.Context, float64) (func(), error) {
	return nil, errors.New("disabled")
}
func TestAdmissionBlocksSpotAndWalletSpend(t *testing.T) {
	store := &blockedStore{newFakeStore()}
	svc := hedgelessService()
	dex, wallet := &fakeHedgelessDEX{}, &fakeHedgelessWallet{}
	tf := New(svc, store).WithHedgelessExecution(dex, wallet)
	for _, order := range []Order{persistOrder(), hedgelessOrder("hodlhodl")} {
		if _, err := tf.Run(context.Background(), order); err == nil || err.Error() != "disabled" {
			t.Fatalf("admission: %v", err)
		}
	}
	if svc.preTradeCallCount+svc.spotCallCount+wallet.sendCalls+wallet.payCalls+dex.takeCalls+len(store.rows) != 0 {
		t.Fatal("operation performed before admission")
	}
}

func (*fakeService) PreviewSpotBuy(context.Context, float64, pretrade.Params) error { return nil }
func (*fakeService) CheckHedgeSize(context.Context, string, string, float64, float64, float64) error {
	return nil
}

func TestFirstSpotRechecksNewlyPersistedAdmission(t *testing.T) {
	store := &roboMemory{fakeStore: newFakeStore(), firstSpendErr: db.ErrNewTradesPaused}
	svc := happyFake()
	_, err := New(svc, store).Run(t.Context(), persistOrder())
	if !errors.Is(err, db.ErrNewTradesPaused) || !errors.Is(err, cexaccount.ErrSpotNotSubmitted) || !store.only(t).TransactionComplete || svc.spotCallCount+svc.hedgeCallCount+svc.withdrawCallCount != 0 {
		t.Fatalf("first buy did not retire safely: %v", err)
	}
}

// Matches the 0.001 BTC futures lot used by the Binance simulation.
func (*fakeService) HedgeSizeWithin(_ context.Context, _, _ string, maxBTC float64) (float64, error) {
	return math.Floor(maxBTC*1000+1e-8) / 1000, nil
}
