package tradeflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/bisqexec"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/pretrade"
	"dexTakerController/internal/tradeflow"
	lnd "dexTakerController/internal/wallethub"
)

// docs/exchange-rules.md has the rules from the purchase to the transfer. They are the
// same for every DEX and every exchange. Each case runs the real trade flow and the real
// exchange connectors against a simulated exchange.

// crashPoint is where the process stops once.
type crashPoint string

const (
	beforeBuy      crashPoint = "purchase noted, not sent"
	afterBuy       crashPoint = "purchase sent, result not saved"
	afterBuySaved  crashPoint = "purchase saved"
	beforeAttempt  crashPoint = "before the hedge is noted"
	beforeSend     crashPoint = "hedge noted, not sent"
	afterSend      crashPoint = "hedge sent, result not saved"
	afterLookup    crashPoint = "first hedge order looked up"
	afterHedge     crashPoint = "hedge saved"
	beforeTransfer crashPoint = "transfer noted, not sent"
	afterTransfer  crashPoint = "transfer sent, result not saved"
)

// hedge is the short that must be recorded on the trade.
type hedge int

const (
	none       hedge = iota
	fortyPct         // what the exchange really filled of the planned 0.01 BTC
	everything       // all of the purchase, up to the planned 0.01 BTC
)

type outcome string

const (
	sent     outcome = "BTC sent"
	checking outcome = "still checking"
	stopped  outcome = "stopped for the operator"
	ended    outcome = "ended, nothing owed"
)

type want struct {
	result    outcome
	hedges    int      // hedge orders that reached the exchange
	saved     hedge    // short recorded on the trade
	transfers int      // transfers that reached the exchange
	alert     []string // text the operator must get; nil means no check
}

type ruleCase struct {
	rule, name string
	setup      func(*simExchange)
	crash      crashPoint
	waits      time.Duration      // time that passes after the first run
	later      func(*simExchange) // how the exchange recovers after some checks
	want       want
	// Kraken cannot look up a closed order after a few seconds, or a transfer by our
	// ID, so a trade that depends on such a lookup is never resolved there.
	kraken *want
}

var unhedged, alerted = []string{"unhedged"}, []string{""}

func ruleCases() []ruleCase {
	buys := func(r ...buyReply) func(*simExchange) { return func(x *simExchange) { x.buyReplies = r } }
	hedges := func(r ...hedgeReply) func(*simExchange) { return func(x *simExchange) { x.replies = r } }
	transfers := func(r ...transferReply) func(*simExchange) {
		return func(x *simExchange) { x.transferReplies = r }
	}
	listed := func(x *simExchange) { x.unlisted, x.outage = false, false }
	done := want{result: sent, hedges: 1, saved: everything, transfers: 1}
	doneAlerted := want{result: sent, hedges: 1, saved: everything, transfers: 1, alert: alerted}
	secondHedge := want{result: sent, hedges: 2, saved: everything, transfers: 1}
	partHedged := want{result: stopped, hedges: 1, saved: everything, alert: alerted}
	hedgeUnknown := want{result: checking, hedges: 1, alert: []string{"checking"}}
	hedgeGivenUp := want{result: stopped, hedges: 1, alert: []string{"your turn", "unhedged"}}
	noHedge := want{result: stopped, hedges: 3, alert: unhedged}
	transferUnknown := want{result: checking, hedges: 1, saved: everything, transfers: 1, alert: []string{"checking"}}
	transferGivenUp := want{result: stopped, hedges: 1, saved: everything, transfers: 1, alert: []string{"your turn", "still open"}}
	const limit, hour = 31 * time.Minute, 61 * time.Minute

	return []ruleCase{
		{rule: "worked", name: "bought, hedged and sent", want: done},

		{rule: "partial", name: "half bought", setup: buys(buysHalf), want: partHedged},
		{rule: "partial", name: "half bought, unusual final status", setup: buys(buysHalfOddly), want: partHedged},
		{rule: "partial", name: "bought less than the smallest hedge", setup: buys(buysTooLittle), want: want{result: stopped, alert: unhedged}},
		{rule: "partial", name: "40 percent hedged", setup: hedges(fillsPartly), want: want{result: stopped, hedges: 1, saved: fortyPct, alert: []string{"0.00400000", "unhedged"}}},

		{rule: "nothing", name: "nothing bought", setup: buys(buysNothing), want: want{result: ended}},
		{rule: "nothing", name: "purchase refused", setup: buys(refusesBuy), want: want{result: ended}},
		{rule: "nothing", name: "hedge closed empty once", setup: hedges(closesEmpty, fills), want: secondHedge},
		{rule: "nothing", name: "hedge closed empty once, reply lost", setup: hedges(emptyNoReply, fills), want: secondHedge},
		{rule: "nothing", name: "hedge always closed empty", setup: hedges(closesEmpty), want: noHedge},
		{rule: "nothing", name: "hedge refused once", setup: hedges(refuses, fills), want: secondHedge},
		{rule: "nothing", name: "hedge always refused", setup: hedges(refuses), want: noHedge},
		{rule: "nothing", name: "transfer refused once", setup: transfers(refusesSend, sends), want: want{result: sent, hedges: 1, saved: everything, transfers: 2}},
		{rule: "nothing", name: "transfer always refused", setup: transfers(refusesSend), want: want{result: stopped, hedges: 1, saved: everything, transfers: 3, alert: []string{"your turn", "still on"}}},

		{rule: "not sent", name: "short network error before the hedge", setup: func(x *simExchange) { x.positionFaults = 1 }, want: done},
		{rule: "not sent", name: "exchange unreachable before the hedge", setup: func(x *simExchange) { x.positionFaults = 1000 },
			later: func(x *simExchange) { x.positionFaults = 0 }, want: want{result: sent, hedges: 1, saved: everything, transfers: 1, alert: unhedged}},
		{rule: "not sent", name: "exchange unreachable before the hedge for 30 minutes", setup: func(x *simExchange) { x.positionFaults = 1000 },
			waits: limit, want: want{result: stopped, alert: []string{"your turn", "unhedged"}}},
		{rule: "not sent", name: "exchange unreachable before the transfer", setup: func(x *simExchange) { x.transferFaults = 1000 },
			later: func(x *simExchange) { x.transferFaults = 0 }, want: doneAlerted},
		{rule: "not sent", name: "exchange unreachable before the transfer for 30 minutes", setup: func(x *simExchange) { x.transferFaults = 1000 },
			waits: limit, want: want{result: stopped, hedges: 1, saved: everything, alert: []string{"your turn", "still on"}}},

		{rule: "unknown", name: "purchase reply lost", setup: buys(buysNoReply), want: done},
		{rule: "unknown", name: "hedged amount missing", setup: hedges(hidesAmount), want: hedgeUnknown},
		{rule: "unknown", name: "hedge fills slowly", setup: hedges(staysOpen), later: (*simExchange).fillOpenOrders, want: doneAlerted},
		{rule: "unknown", name: "hedge reply lost, order found", setup: hedges(fillsNoReply), want: done},
		{rule: "unknown", name: "hedge reply lost, exchange unreachable for a while", setup: func(x *simExchange) { x.replies, x.outage = []hedgeReply{fillsNoReply}, true },
			later: listed, want: doneAlerted, kraken: &hedgeUnknown},
		{rule: "unknown", name: "hedge reply lost, order listed late", setup: func(x *simExchange) { x.replies, x.unlisted = []hedgeReply{fillsNoReply}, true },
			later: listed, want: doneAlerted, kraken: &hedgeUnknown},
		{rule: "unknown", name: "hedge order lost", setup: hedges(losesOrder), want: hedgeUnknown},
		{rule: "unknown", name: "hedge unknown for 30 minutes", setup: func(x *simExchange) { x.replies, x.unlisted = []hedgeReply{fillsNoReply}, true },
			waits: limit, later: listed, want: hedgeGivenUp},
		{rule: "unknown", name: "transfer reply lost, transfer found", setup: transfers(sendsNoReply), want: done, kraken: &transferUnknown},
		{rule: "unknown", name: "transfer reply lost, listed late", setup: func(x *simExchange) { x.transferReplies, x.hideTransfers = []transferReply{sendsNoReply}, true },
			later: func(x *simExchange) { x.hideTransfers = false }, want: doneAlerted, kraken: &transferUnknown},
		{rule: "unknown", name: "transfer lost", setup: transfers(losesSend), want: transferUnknown},
		{rule: "unknown", name: "transfer unknown for 30 minutes", setup: transfers(losesSend), waits: limit, want: transferGivenUp},

		{rule: "restart", name: string(beforeBuy), crash: beforeBuy, want: want{result: checking, alert: []string{"checking"}}},
		{rule: "restart", name: string(afterBuy), crash: afterBuy, want: done},
		{rule: "restart", name: "nothing bought, result not saved", crash: afterBuy, setup: buys(buysNothing), want: want{result: ended}},
		{rule: "restart", name: string(afterBuySaved), crash: afterBuySaved, want: done},
		{rule: "restart", name: string(beforeAttempt), crash: beforeAttempt, want: done},
		{rule: "restart", name: string(beforeSend), crash: beforeSend, want: want{result: checking, alert: []string{"checking"}}},
		{rule: "restart", name: string(afterSend), crash: afterSend, want: done, kraken: &hedgeUnknown},
		{rule: "restart", name: "first hedge closed empty", crash: afterLookup, setup: hedges(closesEmpty, fills), want: secondHedge, kraken: &hedgeUnknown},
		{rule: "restart", name: "every hedge closed empty", crash: afterLookup, setup: hedges(closesEmpty), want: noHedge, kraken: &hedgeUnknown},
		{rule: "restart", name: string(afterHedge), crash: afterHedge, want: done},
		{rule: "restart", name: "hedge saved more than an hour after the purchase", crash: afterHedge, waits: hour,
			want: want{result: stopped, hedges: 1, saved: everything, alert: []string{"your turn", "still on"}}},
		{rule: "restart", name: string(beforeTransfer), crash: beforeTransfer, want: want{result: checking, hedges: 1, saved: everything, alert: []string{"checking"}}},
		{rule: "restart", name: string(afterTransfer), crash: afterTransfer, want: done, kraken: &transferUnknown},
	}
}

type crashed struct{}

// simService is the real account service. Only the pre-trade report and the arrival of
// the transfer are replaced.
type simService struct {
	*cexaccount.Service
	x       *simExchange
	crash   crashPoint
	arrived bool // the transfer
}

func (s *simService) stop(at crashPoint) {
	if s.crash == at {
		s.crash = ""
		panic(crashed{})
	}
}

func (s *simService) hedgePhase() (bought bool, sent int) {
	s.x.mu.Lock()
	defer s.x.mu.Unlock()
	return s.x.bought() > 0, s.x.sent
}

func (*simService) PreTradeCheck(context.Context, pretrade.Params) (*pretrade.Report, error) {
	return &pretrade.Report{OK: true, LNDWithdrawAddress: "bc1qtest", ResolvedPaymentMethod: "SEPA"}, nil
}

func (s *simService) GetWithdrawalStatus(_ context.Context, provider, id, _ string) (*cexaccount.WithdrawalStatus, error) {
	if !s.arrived {
		return nil, errors.New("withdrawal is still pending")
	}
	return &cexaccount.WithdrawalStatus{Provider: provider, WithdrawalID: id, CexStatus: "completed", TxHash: "transfer"}, nil
}

func (*simService) LNDPoolBalanceBTC(context.Context, string) (float64, error) { return .1, nil }

func (s *simService) MarketBuyBTCForRefill(ctx context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	s.stop(beforeBuy)
	spot, err := s.Service.MarketBuyBTCForRefill(ctx, amount, p)
	s.stop(afterBuy)
	return spot, err
}

func (s *simService) MarketBuyBTC(ctx context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	s.stop(beforeBuy)
	spot, err := s.Service.MarketBuyBTC(ctx, amount, p)
	s.stop(afterBuy)
	return spot, err
}

func (s *simService) LiveHedgePositionForAccount(ctx context.Context, venue, instrument string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeSnapshot, error) {
	if bought, sent := s.hedgePhase(); bought && sent == 0 {
		s.stop(beforeAttempt)
	}
	return s.Service.LiveHedgePositionForAccount(ctx, venue, instrument, account)
}

func (s *simService) OpenHedgeForAccount(ctx context.Context, venue, instrument, side string, size, leverage float64, clientID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOpenResult, error) {
	s.stop(beforeSend)
	result, err := s.Service.OpenHedgeForAccount(ctx, venue, instrument, side, size, leverage, clientID, account)
	s.stop(afterSend)
	return result, err
}

func (s *simService) QueryHedgeOrderForAccount(ctx context.Context, venue, instrument, orderID, clientID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOrderStatus, error) {
	status, err := s.Service.QueryHedgeOrderForAccount(ctx, venue, instrument, orderID, clientID, account)
	s.stop(afterLookup)
	return status, err
}

func (s *simService) WithdrawSpotToLND(ctx context.Context, provider string, amount float64, address, clientID string) (*lnd.WithdrawFromExchangeResult, error) {
	s.stop(beforeTransfer)
	result, err := s.Service.WithdrawSpotToLND(ctx, provider, amount, address, clientID)
	s.stop(afterTransfer)
	return result, err
}

type alerts struct{ sent []string }

func (*alerts) Enabled() bool { return true }
func (a *alerts) NotifyAnomaly(_ context.Context, _, _, reason, detail string) error {
	a.sent = append(a.sent, reason+": "+detail)
	return nil
}

// trade is one DEX flow. first starts it; next is one later check by the
// background worker that owns this kind of trade.
type trade struct {
	tf          *tradeflow.TradeFlow
	store       *tradeflow.ExchangeTestStore
	first, next func(context.Context)
	reason      func() string
}

func newTradeFlow(svc *simService, store *tradeflow.ExchangeTestStore, a *alerts) *tradeflow.TradeFlow {
	return tradeflow.New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).WithAnomalyNotifier(a)
}

// startHodlHodl also stands for Peach, Mostro and Bisq 2: they share this flow.
func startHodlHodl(_ *testing.T, order tradeflow.Order, svc *simService, a *alerts) trade {
	order.Dex, order.ResolvedRoute.Settlement = "hodlhodl", "onchain_hub"
	store := tradeflow.NewExchangeTestStore()
	tf := newTradeFlow(svc, store, a)
	return trade{tf: tf, store: store,
		first: func(ctx context.Context) { _, _ = tf.Run(ctx, order) },
		next: func(ctx context.Context) { // The same choice as healthcheck.verify.
			row, err := store.GetTransaction(1)
			if err != nil || row.TransactionComplete {
				return
			}
			switch row.Status {
			case db.StatusCexTradeflowStarted, db.StatusCexTradeSuccessful:
				_ = tf.ResumeExchangeTrade(ctx, row)
			}
		},
		reason: func() string { return "" }}
}

func startRoboSats(t *testing.T, order tradeflow.Order, svc *simService, a *alerts) trade {
	store, _ := tradeflow.ExchangeTestRoboSats(t, order)
	tf := tradeflow.WithExchangeTestRoboSats(newTradeFlow(svc, store, a), store)
	run := func(ctx context.Context) { _ = tradeflow.RunExchangeTestRoboSats(ctx, tf, store) }
	return trade{tf: tf, store: store, first: run, next: run, reason: store.JobReason}
}

func startBisq(t *testing.T, order tradeflow.Order, svc *simService, a *alerts) trade {
	t.Helper()
	order = tradeflow.ExchangeTestBisqOrder(order)
	return bisqTrade(t, order, svc, a, db.Transaction{Status: db.StatusCexTradeflowStarted}, tradeflow.WithExchangeTestBisq)
}

func bisqTrade(t *testing.T, order tradeflow.Order, svc *simService, a *alerts, row db.Transaction, connect func(*tradeflow.TradeFlow, tradeflow.Order) *tradeflow.TradeFlow) trade {
	t.Helper()
	store := &bisqStore{ExchangeTestStore: tradeflow.NewExchangeTestStore()}
	tf := connect(newTradeFlow(svc, store.ExchangeTestStore, a), order)
	if err := tf.BindBisqOrder(t.Context(), &order); err != nil {
		t.Fatal(err)
	}
	order.BisqPlan.Version = db.BisqExecutionVersion
	snapshot, err := json.Marshal(order)
	if err != nil {
		t.Fatal(err)
	}
	if row.DexOfferCreation, err = db.MarshalDexOfferCreation(db.DexOfferMeta{ResolvedRoute: order.ResolvedRoute, TradeflowOrder: snapshot, BisqExecution: order.BisqPlan}); err != nil {
		t.Fatal(err)
	}
	row.Dex, row.FiatCurrency = db.DexBisq, "EUR"
	if err := store.CreateTransaction(&row); err != nil {
		t.Fatal(err)
	}
	store.run = db.BisqExecutionRun{TransactionID: 1, Version: db.BisqExecutionVersion, Stage: db.BisqStageAccepted, DeadlineAt: time.Now().Add(4 * time.Hour)}
	executor := bisqexec.New(nil, store, nil, tf).WithEnabled(true).WithWorkerEnabled(true).WithAnomalyNotifier(a)
	run := func(ctx context.Context) { executor.Execute(ctx, 1) }
	return trade{tf: tf, store: store.ExchangeTestStore, first: run, next: run, reason: func() string { return store.run.ReviewReason }}
}

// bisqStore keeps the Bisq run and its action log in memory.
type bisqStore struct {
	*tradeflow.ExchangeTestStore
	run     db.BisqExecutionRun
	actions []db.BisqAction
}

var errUnused = errors.New("not used by the exchange tests")

func (*bisqStore) GetBisqPaymentAccountMapping(context.Context, string, string) (*db.BisqPaymentAccountMapping, error) {
	return nil, errUnused
}
func (*bisqStore) ActiveBisqFundingDestination(context.Context) (*db.BisqFundingDestination, error) {
	return nil, errUnused
}
func (*bisqStore) CreateBisqExecutionQuote(context.Context, *db.BisqExecutionQuote) error {
	return errUnused
}
func (*bisqStore) GetBisqExecutionQuote(context.Context, string) (*db.BisqExecutionQuote, error) {
	return nil, errUnused
}
func (*bisqStore) GetBisqExecutionQuoteByIdempotency(context.Context, string) (*db.BisqExecutionQuote, error) {
	return nil, errUnused
}
func (*bisqStore) AcceptBisqQuote(context.Context, string, string, func(*db.BisqExecutionQuote, time.Time) (*db.Transaction, error)) (*db.Transaction, error) {
	return nil, errUnused
}
func (*bisqStore) ClaimBisqRun(_ context.Context, id uint, owner string) (*db.BisqLease, error) {
	return &db.BisqLease{TransactionID: id, Owner: owner}, nil
}
func (*bisqStore) RenewBisqLease(context.Context, db.BisqLease) error   { return nil }
func (*bisqStore) ReleaseBisqLease(context.Context, db.BisqLease) error { return nil }
func (s *bisqStore) BeginBisqAction(_ context.Context, _ db.BisqLease, a db.BisqAction) (bool, error) {
	for _, old := range s.actions {
		if old.Kind == a.Kind {
			return false, nil
		}
	}
	a.State = "intent"
	s.actions = append(s.actions, a)
	return true, nil
}
func (s *bisqStore) CompleteBisqAction(_ context.Context, _ db.BisqLease, kind string, receipt json.RawMessage) error {
	for i := range s.actions {
		if s.actions[i].Kind == kind {
			s.actions[i].State, s.actions[i].Receipt = "confirmed", receipt
			return nil
		}
	}
	return errors.New("missing action")
}
func (s *bisqStore) GetBisqRun(context.Context, uint) (*db.BisqExecutionRun, []db.BisqAction, error) {
	run := s.run
	return &run, append([]db.BisqAction(nil), s.actions...), nil
}
func (s *bisqStore) ListBisqRuns(context.Context) ([]db.BisqExecutionRun, error) {
	return []db.BisqExecutionRun{s.run}, nil
}
func (s *bisqStore) ParkBisqRun(_ context.Context, l db.BisqLease, reason string) error {
	s.run.Stage, s.run.ReviewReason = db.BisqStageReviewRequired, reason
	row, err := s.GetTransaction(l.TransactionID)
	if err != nil {
		return err
	}
	row.SetStatus(db.StatusTransactionNeedsReview, reason)
	return s.UpdateTransaction(row)
}
func (s *bisqStore) AbortUnspentBisqSpot(ctx context.Context, l db.BisqLease, reason string) error {
	if err := s.ParkBisqRun(ctx, l, reason); err != nil {
		return err
	}
	row, err := s.GetTransaction(l.TransactionID)
	if err != nil {
		return err
	}
	row.TransactionComplete = true
	return s.UpdateTransaction(row)
}
func (s *bisqStore) FinishBisqRun(_ context.Context, l db.BisqLease) error {
	s.run.Stage = db.BisqStageTaken
	row, err := s.GetTransaction(l.TransactionID)
	if err != nil {
		return err
	}
	meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil {
		return err
	}
	meta.BisqExecution.Stage = db.BisqStageTaken
	if row.DexOfferCreation, err = db.MarshalDexOfferCreation(meta); err != nil {
		return err
	}
	row.SetStatus(db.StatusDexPositionTaken, "")
	row.DexOfferTaken = time.Now()
	return s.UpdateTransaction(row)
}

// runUntilCrash reports whether the simulated process stopped.
func runUntilCrash(ctx context.Context, pass func(context.Context)) (stopped bool) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(crashed); !ok {
				panic(p)
			}
			stopped = true
		}
	}()
	pass(ctx)
	return false
}

func savedShort(t *testing.T, row *db.Transaction) float64 {
	t.Helper()
	if len(row.CexCounterPositionOpenDetails) == 0 {
		return 0
	}
	var hedge cexaccount.HedgeOpenResult
	if err := json.Unmarshal(row.CexCounterPositionOpenDetails, &hedge); err != nil {
		t.Fatal(err)
	}
	return hedge.BTCNotional
}

// hedgeable is the hedge for the planned 0.01 BTC, or for a smaller purchase,
// rounded down to what the exchange can trade.
func hedgeable(exchange string, bought float64) float64 {
	step := .0001
	if exchange == "binance" {
		step = .001
	}
	return math.Floor(math.Min(bought, .01)/step+1e-6) * step
}

func same(a, b float64) bool { return math.Abs(a-b) < 1e-8 }

// resultOf reads the outcome from the saved trade.
func resultOf(row *db.Transaction) outcome {
	switch {
	case row.TransactionComplete:
		return ended
	case row.Status == db.StatusCexCryptoWithdrawalInitiated:
		return sent
	case strings.HasSuffix(string(row.Status), "NeedsReview"):
		return stopped
	}
	return checking
}

type dexFlow struct {
	name  string
	start func(*testing.T, tradeflow.Order, *simService, *alerts) trade
}

var (
	dexFlows  = []dexFlow{{"hodlhodl", startHodlHodl}, {"robosats", startRoboSats}, {"bisq", startBisq}}
	exchanges = []string{"binance", "kraken", "coinbase"}
)

// newTrade connects one DEX flow to one simulated exchange, in parallel to other tests.
func newTrade(t *testing.T, base tradeflow.Order, keys simKeys, dex dexFlow, exchange string) (*simExchange, *simService, *alerts, trade) {
	t.Helper()
	order := tradeflow.CopyExchangeTestOrder(t, base)
	order.Provider, order.HedgeVenue = exchange, exchange+"_futures"
	order.ResolvedRoute.Provider, order.ResolvedRoute.HedgeVenue = order.Provider, order.HedgeVenue
	t.Parallel()
	x := newSimExchange(t, exchange)
	svc := &simService{x: x, Service: cexaccount.NewService(keys, cexaccount.Config{
		BinanceBaseURL: x.url, BinanceFuturesBaseURL: x.url, KrakenBaseURL: x.url, KrakenFuturesBaseURL: x.url, CoinbaseBaseURL: x.url, CoinbaseINTXBaseURL: x.url}).WithLND(&lnd.Client{})}
	a := &alerts{}
	return x, svc, a, dex.start(t, order, svc, a)
}

func TestExchangeRules(t *testing.T) {
	base := tradeflow.ExchangeTestOrder(t)
	keys := newSimKeys(t)
	for _, tc := range ruleCases() {
		for _, dex := range dexFlows {
			for _, exchange := range exchanges {
				t.Run(fmt.Sprintf("%s/%s/%s/%s", tc.rule, tc.name, dex.name, exchange), func(t *testing.T) {
					x, svc, a, run := newTrade(t, base, keys, dex, exchange)
					svc.crash = tc.crash
					if tc.setup != nil {
						tc.setup(x)
					}
					run.store.AfterSave = func(tx *db.Transaction) {
						if tx.CexBitcoinAmount > 0 {
							svc.stop(afterBuySaved)
						}
						if tx.Status == db.StatusCexTradeSuccessful {
							svc.stop(afterHedge)
						}
					}

					if crashed := runUntilCrash(t.Context(), run.first); crashed != (tc.crash != "") {
						t.Fatalf("simulated crash happened=%t, want %t; bought=%.5f alerts=%q", crashed, tc.crash != "", x.bought(), a.sent)
					}
					x.set(x.timePasses)
					if tc.waits > 0 {
						run.store.Age(t, tc.waits)
					}
					check := func() {
						for range 4 {
							if runUntilCrash(t.Context(), run.next) {
								t.Fatal("unexpected second crash")
							}
						}
					}
					check()
					if tc.later != nil {
						x.set(func() { tc.later(x) })
						check()
					}

					// A dropped connection can still be open on the simulated exchange.
					x.mu.Lock()
					defer x.mu.Unlock()
					w := tc.want
					if exchange == "kraken" && tc.kraken != nil {
						w = *tc.kraken
					}
					row := run.store.Row(t)
					told := strings.Join(append(a.sent, run.reason()), " | ")
					if row.StatusReason != nil {
						told += " | " + *row.StatusReason
					}
					saved, wantSaved := savedShort(t, row), 0.0
					switch w.saved {
					case fortyPct:
						wantSaved = .004
					case everything:
						wantSaved = hedgeable(exchange, x.bought())
					}

					if got := resultOf(row); got != w.result {
						t.Errorf("result: %s, want %s", got, w.result)
					}
					if x.position > x.bought()+1e-8 {
						t.Errorf("hedged %.5f BTC but bought only %.5f", x.position, x.bought())
					}
					if x.sent != w.hedges {
						t.Errorf("hedge orders sent: %d, want %d", x.sent, w.hedges)
					}
					if !same(saved, wantSaved) {
						t.Errorf("saved hedge: %.5f BTC, want %.5f (open on the exchange: %.5f)", saved, wantSaved, x.position)
					}
					if x.transfersSent != w.transfers {
						t.Errorf("transfers sent: %d, want %d", x.transfersSent, w.transfers)
					}
					if len(x.transfers) > 1 {
						t.Errorf("BTC was sent twice: %v", x.transfers)
					}
					if w.result != sent && w.result != ended && len(a.sent) == 0 {
						t.Errorf("no alert was sent")
					}
					if len(a.sent) > 3 {
						t.Errorf("%d alerts were sent: %q", len(a.sent), a.sent)
					}
					for _, text := range w.alert {
						if len(a.sent) == 0 || !strings.Contains(strings.ToLower(told), text) {
							t.Errorf("the operator is not told %q", text)
						}
					}
					if t.Failed() {
						t.Logf("status=%s told=%s", row.Status, told)
					}
				})
			}
		}
	}
}
