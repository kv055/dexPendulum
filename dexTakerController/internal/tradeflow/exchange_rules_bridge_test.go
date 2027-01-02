package tradeflow

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

func TestMain(m *testing.M) {
	exchangeAttemptDelay, exchangeLookupDelay = 5*time.Millisecond, 5*time.Millisecond
	os.Exit(m.Run())
}

// The shared exchange tests run the real Bisq executor, which imports this
// package, so they live in tradeflow_test. This file lends them the existing
// in-memory fakes.

// ExchangeTestStore keeps one trade in memory. AfterSave runs after every save, so
// a test can stop the process at that point.
type ExchangeTestStore struct {
	*roboMemory
	AfterSave func(*db.Transaction)
}

func (s *ExchangeTestStore) UpdateTransaction(tx *db.Transaction) error {
	tx.UpdatedAt = time.Now()
	err := s.roboMemory.UpdateTransaction(tx)
	if err == nil && s.AfterSave != nil {
		s.AfterSave(tx)
	}
	return err
}

// Age moves everything the trade remembers into the past.
func (s *ExchangeTestStore) Age(t *testing.T, d time.Duration) {
	t.Helper()
	tx := s.only(t)
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatal(err)
	}
	refill, err := decodeRefillDetails(tx.BTCPoolRefillDetails)
	if err != nil {
		t.Fatal(err)
	}
	times := []*time.Time{meta.PurchaseSentAt, meta.CheckingSince, &tx.CexTransactionTimestamp, &tx.DexOfferTaken, &tx.UpdatedAt, &refill.RetryUntil}
	for i := range refill.Attempts {
		times = append(times, &refill.Attempts[i].CreatedAt, &refill.Attempts[i].SpotBoughtAt)
	}
	for _, at := range times {
		if at != nil && !at.IsZero() {
			*at = at.Add(-d)
		}
	}
	if len(tx.BTCPoolRefillDetails) > 0 {
		if tx.BTCPoolRefillDetails, err = json.Marshal(refill); err != nil {
			t.Fatal(err)
		}
	}
	hedges := meta.HedgeAttempts
	if meta.RefundHedge != nil {
		hedges = meta.RefundHedge.Attempts
	}
	for i := range hedges {
		at, err := time.Parse(time.RFC3339, hedges[i].At)
		if err != nil {
			t.Fatal(err)
		}
		hedges[i].At = at.Add(-d).Format(time.RFC3339)
	}
	if meta.Transfer != nil {
		for i := range meta.Transfer.Attempts {
			meta.Transfer.Attempts[i].At = meta.Transfer.Attempts[i].At.Add(-d)
		}
	}
	if tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta); err != nil {
		t.Fatal(err)
	}
}

func (s *ExchangeTestStore) Row(t *testing.T) *db.Transaction { return s.only(t) }
func (s *ExchangeTestStore) JobReason() string                { return s.job.LastError }
func (s *ExchangeTestStore) JobState() string                 { return s.job.State }

func NewExchangeTestStore() *ExchangeTestStore {
	return &ExchangeTestStore{roboMemory: &roboMemory{fakeStore: newFakeStore()}}
}

// ExchangeTestOrder is a profitable 0.01 BTC trade. It sets the size limits for
// the whole test, so call it once before any parallel subtest starts.
func ExchangeTestOrder(t *testing.T) Order {
	t.Setenv("BINANCE_SPOT_MAX_SLIPPAGE_PCT", "1.5")
	return simulationOrder(t)
}

func ExchangeTestRoboSats(t *testing.T, o Order) (*ExchangeTestStore, Order) {
	o.ResolvedRoute.Settlement, o.ResolvedRoute.NeedsLightning = "onchain_swap", true
	o.RequiredBTCLiquidity, o.ResolvedRoute.RequiredBTCLiquidity = .0103, .0103
	o.RoutingFeeAllowanceSat, o.ResolvedRoute.RoutingFeeAllowanceSat = 30, 30
	r, o := queuedRoboSats(t, o)
	return &ExchangeTestStore{roboMemory: r}, o
}

func WithExchangeTestRoboSats(tf *TradeFlow, s *ExchangeTestStore) *TradeFlow {
	return tf.WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).
		WithRoboSats(&robosats.Coordinator{Store: s.roboMemory}, true, nil, nil)
}

func RunExchangeTestRoboSats(ctx context.Context, tf *TradeFlow, s *ExchangeTestStore) error {
	return tf.runRoboSatsJob(ctx, s, s.job)
}

func ExchangeTestBisqOrder(o Order) Order {
	o.Dex, o.BisqPlan = "bisq", sampleBisqPlan()
	o.RequiredBTCLiquidity, o.SecurityDepositBTC = .0116, .0015
	o.ResolvedRoute.Settlement = "onchain_direct"
	o.RequiredCapital, o.ResolvedRoute.RequiredCapital = 700, 700
	o.BisqPlan.MaxCexFiatSpend, o.BisqPlan.MaxFundingFeeSats = 701, 2_500
	return o
}

func WithExchangeTestBisq(tf *TradeFlow, o Order) *TradeFlow {
	tf.WithChainConfirmationSource(&fakeBisqChainSource{})
	return tf.WithBisqStepDriver(&ProductionBisqStepDriver{TF: tf, Bisq: &fakeBisqDaemon{}, Whitelist: fakeBisqWhitelist{addrs: []string{o.BisqPlan.FundingAddress}}})
}

// CopyExchangeTestOrder gives each subtest its own route and plan.
func CopyExchangeTestOrder(t *testing.T, o Order) Order {
	t.Helper()
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	var out Order
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// ---- Trades without a hedge ----

// ExchangeTestRefillOrder is the same trade, but paid from our own wallet.
func ExchangeTestRefillOrder(o Order, dex string) Order {
	o.Dex, o.TradeMode, o.ResolvedRoute.TradeMode = dex, cexaccount.TradeModeHedgelessDoubleCollateral, cexaccount.TradeModeHedgelessDoubleCollateral
	o.HedgeVenue, o.HedgeSide, o.HedgeNotionalBTC, o.Leverage = "", "", 0, 0
	o.RequiredBTCLiquidity = o.BTCAmount
	return o
}

// ExchangeTestDEX takes every offer. OnTake runs each time.
type ExchangeTestDEX struct {
	OnTake func()
	store  *ExchangeTestStore
}

func (d *ExchangeTestDEX) Take(_ context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error) {
	d.OnTake()
	sats := dexaccount.BTCToSats(in.BTCAmount)
	execution := map[string]any{"exchange": in.Exchange, "contract_id": "contract-1"}
	switch in.Exchange {
	case "robosats":
		execution["robosats_funded"], execution["payment_hash"] = true, "escrow"
		d.store.session = &robosats.Session{Funded: true, PreparationComplete: true, Phase: robosats.PhaseChatSent,
			Request:  robosats.TakeRequest{RequestID: in.RequestID, BondFeeSat: 5, EscrowFeeSat: 5},
			Payments: map[string]*robosats.Payment{"escrow": {Purpose: "escrow", AmountSat: sats, Hash: "escrow"}}}
	case "hodlhodl":
		execution["volume_sat"] = sats
	case "peachbitcoin":
		execution["amount_sat"] = sats
	}
	return &dexaccount.TakeResult{Execution: execution, DepositAddress: "bc1qescrow"}, nil
}
func (*ExchangeTestDEX) CheckRoboSats(context.Context, dexaccount.OfferInput) error { return nil }
func (*ExchangeTestDEX) ResolveDeposit(context.Context, string, map[string]any) (string, string, error) {
	return "", "", nil
}

// WithExchangeTestRefill connects our own wallet and a DEX that takes every offer.
func WithExchangeTestRefill(tf *TradeFlow, s *ExchangeTestStore, onTake func()) *TradeFlow {
	return tf.WithHedgelessExecution(&ExchangeTestDEX{OnTake: onTake, store: s}, &fakeHedgelessWallet{}).
		WithRoboSats(&robosats.Coordinator{Store: s.roboMemory}, true, nil, nil).WithChainConfirmationSource(confirmedChain{})
}

// WithExchangeTestSale is how the DEX answers when it is asked about the trade.
func WithExchangeTestSale(tf *TradeFlow, answer func() (problem string, err error)) *TradeFlow {
	return tf.WithSaleCheck(func(context.Context, *db.Transaction) (string, error) { return answer() })
}

func RunExchangeTestRefill(ctx context.Context, tf *TradeFlow) { tf.runRefillOnce(ctx) }

func WithExchangeTestBisqRefill(tf *TradeFlow, o Order, onTake func()) *TradeFlow {
	trade := &bisq.Trade{TradeID: "contract-1", OfferID: o.OfferID, TradeAmountSats: o.BisqPlan.TradeAmountSats, TradeVolume: "550.00 EUR", DepositTxID: strings.Repeat("b", 64)}
	wallet := &fakePreparedFundingWallet{leaseDuration: time.Hour}
	tf.WithHedgelessExecution(&ExchangeTestDEX{}, wallet).WithChainConfirmationSource(confirmedChain{})
	return tf.WithBisqStepDriver(&ProductionBisqStepDriver{TF: tf, Bisq: &takingBisqDaemon{&fakeBisqDaemon{takeTrade: trade, foundTrade: trade, walletSats: int64(o.BisqPlan.TotalToPaySats)}, onTake}})
}

type takingBisqDaemon struct {
	*fakeBisqDaemon
	onTake func()
}

func (d *takingBisqDaemon) GuardedTakeOffer(ctx context.Context, offer string, p bisq.GuardedTakeOfferParams) (*bisq.Trade, error) {
	d.onTake()
	return d.fakeBisqDaemon.GuardedTakeOffer(ctx, offer, p)
}
