package tradeflow

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"dexTakerController/internal/db"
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
	for _, at := range []*time.Time{meta.PurchaseSentAt, meta.CheckingSince, &tx.CexTransactionTimestamp} {
		if at != nil {
			*at = at.Add(-d)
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
	o.BisqPlan.MaxCexFiatSpend = 701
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
