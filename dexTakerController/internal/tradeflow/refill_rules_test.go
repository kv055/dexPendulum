package tradeflow_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
)

// docs/exchange-rules.md has the rules for trades without a hedge. The DEX is paid from
// our own wallet, then the same BTC is bought and sent to our wallet. Each case runs the
// real trade flow of every DEX against every simulated exchange.

const (
	dexHasBTC crashPoint = "DEX has the BTC, purchase not noted"
	waiting   outcome    = "still trying to buy"
	derailed  outcome    = "the sale itself was stopped"
)

// share is how much of the planned BTC was bought.
type share int

const (
	nothing share = iota
	half
	almost
	all
)

type refillWant struct {
	result    outcome
	orders    int // purchases that reached the exchange
	bought    share
	transfers int // transfers that reached the exchange
	alert     []string
}

type refillCase struct {
	rule, name string
	setup      func(*simExchange) // once the DEX has the BTC
	crash      crashPoint
	waits      time.Duration      // time that passes after the first run
	later      func(*simExchange) // how things change after some checks
	want       refillWant
	kraken     *refillWant // Kraken cannot look up a transfer by our ID.
}

func refillCases() []refillCase {
	buys := func(r ...buyReply) func(*simExchange) { return func(x *simExchange) { x.buyReplies = r } }
	transfers := func(r ...transferReply) func(*simExchange) {
		return func(x *simExchange) { x.transferReplies = r }
	}
	yourTurn := func(more ...string) []string { return append([]string{"your turn"}, more...) }
	done := refillWant{result: sent, orders: 1, bought: all, transfers: 1}
	doneAlerted := refillWant{result: sent, orders: 1, bought: all, transfers: 1, alert: alerted}
	twoOrders := refillWant{result: sent, orders: 2, bought: all, transfers: 1}
	transferUnknown := refillWant{result: checking, orders: 1, bought: all, transfers: 1, alert: []string{"checking"}}
	notSent := func(transfers int) refillWant {
		return refillWant{result: stopped, orders: 1, bought: all, transfers: transfers, alert: yourTurn("still on")}
	}
	const few, limit, hour = 4 * time.Minute, 31 * time.Minute, 61 * time.Minute

	return []refillCase{
		{rule: "worked", name: "bought and sent", want: done},

		{rule: "partial", name: "half bought", setup: buys(buysHalf, buysAll), want: twoOrders},
		{rule: "partial", name: "half bought, unusual final status", setup: buys(buysHalfOddly, buysAll), want: twoOrders},
		{rule: "partial", name: "half bought, reply lost", setup: buys(halfNoReply, buysAll), want: twoOrders},
		{rule: "partial", name: "half bought, then nothing for an hour", setup: buys(buysHalf, buysNothing), waits: hour,
			want: refillWant{result: stopped, orders: 1, bought: half, alert: yourTurn("still on")}},
		{rule: "partial", name: "half bought, then above the price limit", setup: func(x *simExchange) { x.buyReplies, x.askLater = []buyReply{buysHalf, buysAll}, 50600 },
			want: refillWant{result: waiting, orders: 1, bought: half, alert: alerted}},
		{rule: "partial", name: "less missing than the smallest transfer", setup: buys(buysMost, buysAll), want: twoOrders},
		{rule: "partial", name: "less missing than the smallest order", setup: buys(buysAlmostAll),
			want: refillWant{result: stopped, orders: 1, bought: almost, alert: yourTurn("smallest order")}},

		{rule: "nothing", name: "nothing bought once", setup: buys(buysNothing, buysAll), want: twoOrders},
		{rule: "nothing", name: "purchase refused once", setup: buys(refusesBuy, buysAll), want: twoOrders},
		{rule: "nothing", name: "purchase refused for an hour", setup: buys(refusesBuy), waits: hour, want: refillWant{result: stopped, orders: 1, alert: yourTurn()}},
		{rule: "nothing", name: "price above the limit for a while", setup: func(x *simExchange) { x.ask = 51000 }, later: func(x *simExchange) { x.ask = 49900 }, want: doneAlerted},
		{rule: "nothing", name: "price above the limit for an hour", setup: func(x *simExchange) { x.ask = 51000 }, waits: hour, want: refillWant{result: stopped, alert: yourTurn()}},
		{rule: "nothing", name: "transfer refused once", setup: transfers(refusesSend, sends), want: refillWant{result: sent, orders: 1, bought: all, transfers: 2}},
		{rule: "nothing", name: "transfer always refused", setup: transfers(refusesSend), want: notSent(3)},

		{rule: "not sent", name: "exchange unreachable before the purchase", setup: func(x *simExchange) { x.noPrices = true },
			later: func(x *simExchange) { x.noPrices = false }, want: doneAlerted},
		{rule: "not sent", name: "exchange unreachable before the transfer", setup: func(x *simExchange) { x.transferFaults = 1000 },
			later: func(x *simExchange) { x.transferFaults = 0 }, want: doneAlerted},
		{rule: "not sent", name: "exchange unreachable before the transfer for 30 minutes", setup: func(x *simExchange) { x.transferFaults = 1000 },
			waits: limit, want: notSent(0)},

		{rule: "unknown", name: "purchase reply lost", setup: buys(buysNoReply), want: done},
		{rule: "unknown", name: "purchase reply lost, exchange unreachable for a while", waits: few,
			setup: func(x *simExchange) { x.buyReplies, x.buyOutage = []buyReply{buysNoReply}, true },
			later: func(x *simExchange) { x.buyOutage = false }, want: doneAlerted},
		{rule: "unknown", name: "purchase lost", setup: buys(losesBuy), waits: few, want: refillWant{result: checking, orders: 1, alert: []string{"checking"}}},
		{rule: "unknown", name: "purchase unknown for 30 minutes", setup: buys(losesBuy), waits: limit, want: refillWant{result: stopped, orders: 1, alert: yourTurn("still unknown")}},
		{rule: "unknown", name: "transfer reply lost, transfer found", setup: transfers(sendsNoReply), want: done, kraken: &transferUnknown},
		{rule: "unknown", name: "transfer reply lost, listed late", waits: few,
			setup: func(x *simExchange) { x.transferReplies, x.hideTransfers = []transferReply{sendsNoReply}, true },
			later: func(x *simExchange) { x.hideTransfers = false }, want: doneAlerted, kraken: &transferUnknown},
		{rule: "unknown", name: "transfer lost", setup: transfers(losesSend), waits: few, want: transferUnknown},
		{rule: "unknown", name: "transfer unknown for 30 minutes", setup: transfers(losesSend), waits: limit,
			want: refillWant{result: stopped, orders: 1, bought: all, transfers: 1, alert: yourTurn("still unknown")}},

		{rule: "restart", name: string(dexHasBTC), crash: dexHasBTC, waits: few, want: done},
		{rule: "restart", name: string(beforeBuy), crash: beforeBuy, waits: few, want: refillWant{result: checking, alert: []string{"checking"}}},
		{rule: "restart", name: string(afterBuy), crash: afterBuy, waits: few, want: done},
		{rule: "restart", name: "nothing bought, result not saved", crash: afterBuy, waits: few, setup: buys(buysNothing, buysAll), want: twoOrders},
		{rule: "restart", name: "half bought, result not saved", crash: afterBuy, waits: few, setup: buys(buysHalf, buysAll), want: twoOrders},
		{rule: "restart", name: string(afterBuySaved), crash: afterBuySaved, waits: few, want: done},
		{rule: "restart", name: "half bought and saved", crash: afterBuySaved, waits: few, setup: buys(buysHalf, buysAll), want: twoOrders},
		{rule: "restart", name: "purchase saved more than an hour ago", crash: afterBuySaved, waits: hour, want: done},
		{rule: "restart", name: string(beforeTransfer), crash: beforeTransfer, waits: few, want: refillWant{result: checking, orders: 1, bought: all, alert: []string{"checking"}}},
		{rule: "restart", name: string(afterTransfer), crash: afterTransfer, waits: few, want: done, kraken: &transferUnknown},

		{rule: "DEX", name: "trade ended before the purchase", crash: dexHasBTC, waits: few, setup: func(x *simExchange) { x.dexProblem = "contract canceled" },
			want: refillWant{result: stopped, alert: yourTurn("contract canceled")}},
		{rule: "DEX", name: "no answer before the purchase", crash: dexHasBTC, waits: few, setup: func(x *simExchange) { x.dexSilent = true },
			later: func(x *simExchange) { x.dexSilent = false }, want: doneAlerted},
		{rule: "DEX", name: "trade ended after half was bought", waits: few, setup: func(x *simExchange) { x.buyReplies, x.dexProblem = []buyReply{buysHalf, buysAll}, "contract canceled" },
			want: refillWant{result: stopped, orders: 1, bought: half, alert: yourTurn("contract canceled", "still on")}},
		{rule: "DEX", name: "trade ended after everything was bought", crash: afterBuySaved, waits: few, setup: func(x *simExchange) { x.dexProblem = "contract canceled" }, want: done},
	}
}

// refillRecord is the part of the saved trade that these tests read.
type refillRecord struct {
	Attempts []struct {
		Spot       *cexaccount.SpotOrderResult `json:"spot"`
		Withdrawal *tradeflow.WithdrawalResult `json:"withdrawal"`
	} `json:"attempts"`
	LastError string `json:"last_error"`
}

func refillOf(t *testing.T, row *db.Transaction) (r refillRecord) {
	t.Helper()
	if len(row.BTCPoolRefillDetails) > 0 {
		if err := json.Unmarshal(row.BTCPoolRefillDetails, &r); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// refillResult reads the outcome from the saved trade.
func refillResult(row *db.Transaction) outcome {
	if row.Status != db.StatusDexPositionTaken {
		return derailed
	}
	switch row.BTCPoolRefillStatus {
	case "pending":
		return waiting
	case "needs_review":
		return stopped
	case "withdrawal_initiated":
		return sent
	}
	return checking
}

func refillFlow(name string) dexFlow {
	return dexFlow{name, func(t *testing.T, order tradeflow.Order, svc *simService, a *alerts) trade {
		order = tradeflow.ExchangeTestRefillOrder(order, name)
		sale := func(tf *tradeflow.TradeFlow) *tradeflow.TradeFlow {
			return tradeflow.WithExchangeTestSale(tf, svc.x.sale)
		}
		var run trade
		switch name {
		case "bisq":
			order = tradeflow.ExchangeTestBisqOrder(order)
			row := db.Transaction{Status: db.StatusHedgelessTradeStarted, TradeMode: order.TradeMode, BTCPoolRefillStatus: "pending"}
			run = bisqTrade(t, order, svc, a, row, func(tf *tradeflow.TradeFlow, o tradeflow.Order) *tradeflow.TradeFlow {
				return sale(tradeflow.WithExchangeTestBisqRefill(tf, o, svc.x.taken))
			})
		case "robosats":
			store, _ := tradeflow.ExchangeTestRoboSats(t, order)
			tf := sale(tradeflow.WithExchangeTestRefill(newTradeFlow(svc, store, a), store, svc.x.taken))
			job := func(ctx context.Context) { _ = tradeflow.RunExchangeTestRoboSats(ctx, tf, store) }
			run = trade{tf: tf, store: store, first: job, next: job, reason: store.JobReason}
		default:
			order.ResolvedRoute.Settlement = "onchain_hub"
			store := tradeflow.NewExchangeTestStore()
			tf := sale(tradeflow.WithExchangeTestRefill(newTradeFlow(svc, store, a), store, svc.x.taken))
			run = trade{tf: tf, store: store,
				first: func(ctx context.Context) {
					if _, err := tf.Run(ctx, order); err != nil {
						t.Errorf("the trade did not start: %v", err)
					}
				},
				next: func(context.Context) {}, reason: func() string { return "" }}
		}
		// Every DEX uses the same background worker. Only Bisq needs it for the first purchase.
		first, next := run.first, run.next
		if name == "bisq" {
			run.first = func(ctx context.Context) { first(ctx); tradeflow.RunExchangeTestRefill(ctx, run.tf) }
		}
		run.next = func(ctx context.Context) { next(ctx); tradeflow.RunExchangeTestRefill(ctx, run.tf) }
		return run
	}}
}

func TestRefillRules(t *testing.T) {
	base := tradeflow.ExchangeTestOrder(t)
	keys := newSimKeys(t)
	for _, tc := range refillCases() {
		for _, dex := range []string{"hodlhodl", "peachbitcoin", "robosats", "bisq"} {
			for _, exchange := range exchanges {
				t.Run(fmt.Sprintf("%s/%s/%s/%s", tc.rule, tc.name, dex, exchange), func(t *testing.T) {
					x, svc, a, run := newTrade(t, base, keys, refillFlow(dex), exchange)
					x.refill, x.onTake = true, func() {
						if tc.setup != nil {
							tc.setup(x)
						}
					}
					svc.crash = tc.crash
					run.store.AfterSave = func(tx *db.Transaction) {
						if tx.Status == db.StatusDexPositionTaken || (dex != "bisq" && len(tx.CexToDexWithdrawalTxDetails) > 0) {
							svc.stop(dexHasBTC)
						}
						if r := refillOf(t, tx); len(r.Attempts) > 0 && r.Attempts[0].Spot != nil {
							svc.stop(afterBuySaved)
						}
					}

					if crashed := runUntilCrash(t.Context(), run.first); crashed != (tc.crash != "") {
						t.Fatalf("simulated crash happened=%t, want %t; bought=%.5f alerts=%q", crashed, tc.crash != "", x.bought(), a.sent)
					}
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
					w := tc.want
					if exchange == "kraken" && tc.kraken != nil {
						w = *tc.kraken
					}
					row := run.store.Row(t)
					saved := refillOf(t, row)
					told := strings.Join(append(a.sent, saved.LastError, run.reason()), " | ")
					if row.StatusReason != nil {
						told += " | " + *row.StatusReason
					}

					if got := refillResult(row); got != w.result {
						t.Errorf("result: %s, want %s", got, w.result)
					}
					if x.buysSent != w.orders {
						t.Errorf("purchases sent: %d, want %d", x.buysSent, w.orders)
					}
					planned := 0.0
					if len(x.buys) > 0 {
						planned = x.buys[0].quantity
					}
					if got := x.bought(); got > planned+1e-9 || (got == 0) != (w.bought == nothing) || same(got, planned) != (w.bought == all || planned == 0) ||
						(w.bought == almost) != (got < planned-1e-9 && got > planned*.9) {
						t.Errorf("bought %.5f of %.5f BTC", got, planned)
					}
					if x.transfersSent != w.transfers {
						t.Errorf("transfers sent: %d, want %d", x.transfersSent, w.transfers)
					}
					if len(x.transfers) > 1 {
						t.Errorf("BTC was sent twice: %v", x.transfers)
					}
					for _, transfer := range x.transfers {
						if amount, _ := strconv.ParseFloat(transfer.amount, 64); amount > planned+1e-9 || amount < planned-.00002 {
							t.Errorf("sent %.8f of %.8f BTC", amount, planned)
						}
					}
					if (w.result == checking || w.result == stopped || w.result == waiting) && len(a.sent) == 0 {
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
					x.mu.Unlock()
					if w.result == sent {
						svc.arrived = true
						check()
						want := "restored"
						if dex == "bisq" {
							want = "awaiting_security_deposit" // The DEX returns it after the sale.
						}
						if got := run.store.Row(t).BTCPoolRefillStatus; got != want {
							t.Errorf("after the BTC arrived: %s, want %s", got, want)
						}
					}
					if t.Failed() {
						t.Logf("status=%s refill=%s told=%s", row.Status, row.BTCPoolRefillStatus, told)
					}
				})
			}
		}
	}
}
